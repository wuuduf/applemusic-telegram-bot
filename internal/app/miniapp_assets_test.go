package app

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func getMiniAsset(handler http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest("GET", path, nil)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestMiniAssetsAreCachedAndCompressed(t *testing.T) {
	handler := testMiniApp(t, 1).handler()
	page := getMiniAsset(handler, "/", nil)
	links := regexp.MustCompile(`(?:href|src)="((?:style\.css|app\.js)\?v=[0-9a-f]{16})"`).FindAllStringSubmatch(page.Body.String(), -1)
	if len(links) != 2 {
		t.Fatalf("index.html must link to versioned files, got %v", links)
	}
	const forever, revalidate = "public, max-age=31536000, immutable", "no-cache"
	for path, policy := range map[string]string{
		"/": revalidate, "/" + links[0][1]: forever, "/" + links[1][1]: forever,
		// A page of an older version must not pin the new file to its old address.
		"/app.js": revalidate, "/app.js?v=0123456789abcdef": revalidate,
	} {
		plain := getMiniAsset(handler, path, nil)
		zipped := getMiniAsset(handler, path, map[string]string{"Accept-Encoding": "br, gzip;q=0.8"})
		for _, response := range []*httptest.ResponseRecorder{plain, zipped} {
			header := response.Header()
			if response.Code != 200 || header.Get("Cache-Control") != policy || header.Get("Vary") != "Accept-Encoding" ||
				header.Get("Content-Length") != strconv.Itoa(response.Body.Len()) || header.Get("Content-Security-Policy") == "" {
				t.Fatalf("%s: unexpected response %d %v", path, response.Code, header)
			}
			again := getMiniAsset(handler, path, map[string]string{"Accept-Encoding": map[bool]string{true: "gzip"}[response == zipped], "If-None-Match": header.Get("ETag")})
			if again.Code != 304 || again.Body.Len() != 0 {
				t.Fatalf("%s: revalidation got %d with %d bytes", path, again.Code, again.Body.Len())
			}
		}
		if plain.Header().Get("Content-Encoding") != "" || zipped.Header().Get("Content-Encoding") != "gzip" ||
			plain.Header().Get("ETag") == zipped.Header().Get("ETag") || zipped.Body.Len() > plain.Body.Len()/2 {
			t.Fatalf("%s: plain %v, zipped %v", path, plain.Header(), zipped.Header())
		}
		reader, err := gzip.NewReader(zipped.Body)
		if err != nil {
			t.Fatal(err)
		}
		if content, err := io.ReadAll(reader); err != nil || string(content) != plain.Body.String() {
			t.Fatalf("%s: compressed content differs (%v)", path, err)
		}
	}
	for _, path := range []string{"/api/v1/me", "/missing"} {
		if policy := getMiniAsset(handler, path, nil).Header().Get("Cache-Control"); policy != "no-store" {
			t.Fatalf("%s: Cache-Control %q, want no-store", path, policy)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for header, want := range map[string]bool{
		"": false, "gzip": true, "GZIP": true, "gzip, deflate, br": true, "br;q=1, gzip;q=0.5": true,
		"gzip;q=0": false, "gzip; q=0.0": false, "br": false, "x-gzip": false, "gzip;q=wrong": false,
	} {
		if got := acceptsGzip([]string{header}); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
	if !acceptsGzip([]string{"br", "gzip"}) {
		t.Error("a second Accept-Encoding header was ignored")
	}
}

// miniPageScript runs the real app.js with a document that accepts everything,
// then prints the value of an expression as JSON.
const miniPageScript = `
const vm = require("vm")
const element = () => { const node = function () {}; node.own = {}; return new Proxy(node, {
  get: (node, key) => key === Symbol.toPrimitive ? () => "" : key === Symbol.iterator ? undefined : key in node.own ? node.own[key] : (node.own[key] = element()),
  set: (node, key, value) => { node.own[key] = value; return true },
  apply: () => element(),
}) }
const nodes = new Map()
const document = element()
document.querySelector = name => { if (!nodes.has(name)) nodes.set(name, element()); return nodes.get(name) }
document.querySelectorAll = () => []
const page = {document, URLSearchParams, setTimeout, clearTimeout, console, location: {search: ""},
  matchMedia: () => ({matches: false, addEventListener() {}})}
page.window = page
vm.createContext(page)
let source = ""
process.stdin.on("data", data => source += data).on("end", () => {
  vm.runInContext(source, page)
  console.log(JSON.stringify(vm.runInContext(process.argv[1], page)))
  process.exit(0)
})
`

func evalMiniPage(t *testing.T, expression string, target any) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	source, err := miniAssets.ReadFile("miniapp/app.js")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, "-e", miniPageScript, expression)
	command.Stdin = strings.NewReader(string(source))
	var problems strings.Builder
	command.Stderr = &problems
	output, err := command.Output()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, problems.String())
	}
	if err := json.Unmarshal(output, target); err != nil {
		t.Fatalf("%v in %q", err, output)
	}
}

func TestMiniCoversFitTheirPlace(t *testing.T) {
	const base = "https://is1-ssl.mzstatic.com/image/thumb/Music/480x480/a.jpg/"
	var html map[string]string
	evalMiniPage(t, `(() => {
		const url = "`+base+`480x480bb.jpg"
		const card = kind => ({kind, id: "1", storefront: "us", name: "n", artist: "a", cover: url})
		const list = kind => { cards = [card(kind)]; renderCards(false); return results.innerHTML }
		return {
			large: cover(card("album")), missing: cover({cover: ""}, "small"), other: cover({cover: "https://a.mzstatic.com/x.jpg"}, "small"),
			albums: list("album"), songs: list("song"), artists: list("artist"),
			task: taskCard({id: "t", created: "2026-01-01T00:00:00Z", status: "succeeded", options: {format: "aac"}, items: [], album: card("album")}),
		}
	})()`, &html)
	large, small := base+"480x480bb.jpg", base+"160x160bb.jpg"
	for _, name := range []string{"songs", "artists", "task"} {
		if !strings.Contains(html[name], `src="`+small+`"`) || strings.Contains(html[name], large) {
			t.Errorf("%s must use the small cover: %s", name, html[name])
		}
	}
	if !strings.Contains(html["large"], `src="`+large+`"`) || strings.Contains(html["large"], small) {
		t.Errorf("album page must use the large cover: %s", html["large"])
	}
	// The album list is 64 px wide on desktops and a grid on phones.
	if want := `src="` + large + `" srcset="` + small + ` 160w, ` + large + ` 480w" sizes="(max-width: 760px) 50vw, 64px"`; !strings.Contains(html["albums"], want) {
		t.Errorf("album list must offer both covers: %s", html["albums"])
	}
	if strings.Contains(html["missing"], "src") || !strings.Contains(html["other"], `src="https://a.mzstatic.com/x.jpg"`) {
		t.Errorf("covers without a size: %q, %q", html["missing"], html["other"])
	}
}
