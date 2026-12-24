package app

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// miniAsset is one file of the Mini App page. The files are part of the
// binary, so they are hashed and compressed only once.
type miniAsset struct {
	contentType string
	version     string // hash of the content
	versioned   bool   // index.html links to it with ?v=<version>
	plain       []byte
	zipped      []byte
}

var miniStaticAssets = sync.OnceValue(func() map[string]miniAsset {
	read := func(name string) string {
		data, err := miniAssets.ReadFile("miniapp/" + name)
		if err != nil {
			panic(err) // embedded at build time
		}
		return string(data)
	}
	style := newMiniAsset("text/css; charset=utf-8", read("style.css"), true)
	script := newMiniAsset("text/javascript; charset=utf-8", read("app.js"), true)
	page := strings.NewReplacer(
		`href="style.css"`, `href="style.css?v=`+style.version+`"`,
		`src="app.js"`, `src="app.js?v=`+script.version+`"`,
	).Replace(read("index.html"))
	return map[string]miniAsset{
		"GET /{$}":       newMiniAsset("text/html; charset=utf-8", page, false),
		"GET /style.css": style,
		"GET /app.js":    script,
	}
})

func newMiniAsset(contentType, content string, versioned bool) miniAsset {
	var zipped bytes.Buffer
	// Neither call can fail: the level is valid and the buffer takes every write.
	writer, _ := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	_, _ = writer.Write([]byte(content))
	_ = writer.Close()
	return miniAsset{contentType: contentType, version: miniDigest(content)[:16], versioned: versioned,
		plain: []byte(content), zipped: zipped.Bytes()}
}

func (asset miniAsset) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	header := writer.Header()
	header.Set("Content-Type", asset.contentType)
	header.Set("Vary", "Accept-Encoding")
	header.Set("Cache-Control", "no-cache")
	// A page from before an update asks for the old hash and gets the new
	// content, which must not be kept under that address.
	if asset.versioned && request.URL.Query().Get("v") == asset.version {
		header.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	body, tag := asset.plain, asset.version
	if acceptsGzip(request.Header.Values("Accept-Encoding")) {
		body, tag = asset.zipped, tag+"-gzip"
		header.Set("Content-Encoding", "gzip")
		header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	header.Set("ETag", `"`+tag+`"`)
	http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(body))
}

func acceptsGzip(accepted []string) bool {
	for coding := range strings.SplitSeq(strings.Join(accepted, ","), ",") {
		name, params, _ := strings.Cut(coding, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		weight, given := strings.CutPrefix(strings.ToLower(strings.TrimSpace(params)), "q=")
		if !given {
			return true
		}
		value, err := strconv.ParseFloat(weight, 64)
		return err == nil && value > 0
	}
	return false
}
