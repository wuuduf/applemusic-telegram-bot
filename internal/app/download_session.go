package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wuuduf/applemusic-telegram-bot/utils/structs"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

type AudioMeta struct {
	TrackID        string
	VariantKey     string
	Title          string
	Performer      string
	DurationMillis int64
	Format         string
	AlbumName      string
	ComposerName   string
	ReleaseDate    string
	GenreNames     []string
	AudioTraits    []string
	Storefront     string
	HasLyrics      bool
	ContentRating  string
}

type CachedAudio struct {
	FileID     string `json:"file_id"`
	FileSize   int64  `json:"file_size"`
	Compressed bool   `json:"compressed"`
	Format     string `json:"format,omitempty"`
	AACType    string `json:"aac_type,omitempty"` // empty for entries of older versions
	// Differences from what a request normally gets; part of the cache key.
	NoLyrics       bool      `json:"no_lyrics,omitempty"`
	NoCover        bool      `json:"no_cover,omitempty"`
	RequestedFor   string    `json:"requested_for,omitempty"` // format asked for when it only exists as Format
	SizeBytes      int64     `json:"size_bytes,omitempty"`
	BitrateKbps    float64   `json:"bitrate_kbps,omitempty"`
	DurationMillis int64     `json:"duration_millis,omitempty"`
	Title          string    `json:"title,omitempty"`
	Performer      string    `json:"performer,omitempty"`
	AlbumName      string    `json:"album_name,omitempty"`
	GenreNames     []string  `json:"genre_names,omitempty"`
	Storefront     string    `json:"storefront,omitempty"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
}

type CachedDocument struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size,omitempty"`
	// Sent and Missing are set for a ZIP that lacks tracks Apple does not
	// offer in its format.
	Sent    int `json:"sent,omitempty"`
	Missing int `json:"missing,omitempty"`
	// Content tells what an "oversized" note was made for.
	Content   string    `json:"content,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type CachedVideo struct {
	FileID    string    `json:"file_id"`
	FileSize  int64     `json:"file_size,omitempty"`
	Title     string    `json:"title,omitempty"` // empty for entries of older versions
	Performer string    `json:"performer,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type songCommentCacheEntry struct {
	Text      string
	ExpiresAt time.Time
}

type DownloadSession struct {
	Context             context.Context
	Config              structs.ConfigSet
	DlAtmos             bool
	DlAac               bool
	DlSelect            bool
	DlSong              bool
	ForceRedownload     bool
	Counter             structs.Counter
	SkippedVideos       int // music videos this setup cannot download; also in Counter.Error
	NotOffered          int // tracks Apple does not offer in this format; also in Counter.Unavailable
	OkDict              map[string][]int
	LastDownloadedPaths []string
	DownloadedMeta      map[string]AudioMeta
	ActiveProgress      func(phase string, done, total int64)
	StaticCoverDownload bool

	// workspace is the folder of this task; empty when files are kept.
	workspace        string
	releaseWorkspace func()

	// Artwork that needs no second download. Albums with the same name share
	// a folder and its file names, so the folder alone does not identify it.
	coverPaths      map[string]string // cover file by folder
	artworkSources  map[string]string // URL that an artwork file came from
	animatedArtwork map[string]bool   // by animatedArtworkKey

	coverThumbMu sync.Mutex
	coverThumbs  map[coverThumbKey][]byte // at most 200 KB each, usually about 20 KB

	downloadedMetaMu sync.Mutex

	// compressedUploads maps a source file to its size-reduced copy while
	// that file is being uploaded with retries. An empty value means "reuse
	// is wanted, nothing compressed yet".
	compressedUploadMu sync.Mutex
	compressedUploads  map[string]string
}

func (s *DownloadSession) beginCompressedUploadReuse(source string) {
	if s == nil {
		return
	}
	s.compressedUploadMu.Lock()
	defer s.compressedUploadMu.Unlock()
	if s.compressedUploads == nil {
		s.compressedUploads = make(map[string]string)
	}
	if _, ok := s.compressedUploads[source]; !ok {
		s.compressedUploads[source] = ""
	}
}

// endCompressedUploadReuse forgets the source and deletes its compressed copy.
func (s *DownloadSession) endCompressedUploadReuse(source string) {
	if s == nil {
		return
	}
	s.compressedUploadMu.Lock()
	compressed := s.compressedUploads[source]
	delete(s.compressedUploads, source)
	s.compressedUploadMu.Unlock()
	if compressed != "" {
		_ = os.Remove(compressed)
	}
}

func (s *DownloadSession) reusableCompressedUpload(source string) string {
	if s == nil {
		return ""
	}
	s.compressedUploadMu.Lock()
	defer s.compressedUploadMu.Unlock()
	compressed := s.compressedUploads[source]
	if compressed == "" {
		return ""
	}
	if info, err := os.Stat(compressed); err != nil || info.Size() <= 0 {
		return ""
	}
	return compressed
}

// retainCompressedUpload hands the compressed copy to the session when reuse
// was requested for source; it reports whether the session now owns the file.
func (s *DownloadSession) retainCompressedUpload(source string, compressed string) bool {
	if s == nil || compressed == "" {
		return false
	}
	s.compressedUploadMu.Lock()
	defer s.compressedUploadMu.Unlock()
	previous, wanted := s.compressedUploads[source]
	if !wanted {
		return false
	}
	if previous != "" && previous != compressed {
		_ = os.Remove(previous)
	}
	s.compressedUploads[source] = compressed
	return true
}

type JobContext struct {
	Session        *DownloadSession
	Token          string
	Storefront     string
	MediaUserToken string
}

func newDownloadSession(base structs.ConfigSet) *DownloadSession {
	return &DownloadSession{
		Context:             context.Background(),
		Config:              base,
		OkDict:              make(map[string][]int),
		DownloadedMeta:      make(map[string]AudioMeta),
		StaticCoverDownload: true,
	}
}

func (s *DownloadSession) resetState() {
	if s == nil {
		return
	}
	s.DlAtmos = false
	s.DlAac = false
	s.DlSelect = false
	s.DlSong = false
	s.Counter = structs.Counter{}
	s.SkippedVideos = 0
	s.NotOffered = 0
	s.OkDict = make(map[string][]int)
	s.clearDownloadState()
}

func (s *DownloadSession) downloadContext() context.Context {
	if s == nil || s.Context == nil {
		return context.Background()
	}
	return s.Context
}

func inferTelegramAudioFormatFromPath(path string, fallback string) string {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".flac":
		return telegramFormatFlac
	case ".aac":
		return telegramFormatAac
	case ".m4a", ".mp4":
		normalized := normalizeTelegramFormat(fallback)
		if normalized != "" {
			return normalized
		}
		return defaultTelegramFormat
	default:
		normalized := normalizeTelegramFormat(fallback)
		if normalized != "" {
			return normalized
		}
		return defaultTelegramFormat
	}
}

// cacheAACType is the AAC type that audio of the given format is cached under:
// the one this session was asked for, so that the same request finds it again.
// AAC sent in place of another format is always AAC-LC.
func (s *DownloadSession) cacheAACType(format string) string {
	if normalizeTelegramFormat(format) != telegramFormatAac {
		return ""
	}
	if s != nil && s.DlAac {
		if aacType := normalizeTelegramAACType(s.Config.AacType); aacType != "" {
			return aacType
		}
	}
	return defaultTelegramAACType
}

func (s *DownloadSession) recordDownloadedTrack(track *task.Track, format string) {
	if s == nil || track == nil || track.SavePath == "" {
		return
	}
	meta := AudioMeta{
		TrackID:        strings.TrimSpace(track.ID),
		Title:          strings.TrimSpace(track.Resp.Attributes.Name),
		Performer:      strings.TrimSpace(track.Resp.Attributes.ArtistName),
		DurationMillis: int64(track.Resp.Attributes.DurationInMillis),
		Format:         strings.TrimSpace(format),
		AlbumName:      strings.TrimSpace(track.Resp.Attributes.AlbumName),
		ComposerName:   strings.TrimSpace(track.Resp.Attributes.ComposerName),
		ReleaseDate:    strings.TrimSpace(track.Resp.Attributes.ReleaseDate),
		GenreNames:     append([]string(nil), track.Resp.Attributes.GenreNames...),
		AudioTraits:    append([]string(nil), track.Resp.Attributes.AudioTraits...),
		Storefront:     strings.TrimSpace(track.Storefront),
		HasLyrics:      track.Resp.Attributes.HasLyrics,
		ContentRating:  strings.TrimSpace(track.Resp.Attributes.ContentRating),
	}
	if meta.TrackID != "" {
		if override, ok := popSearchMeta(meta.TrackID); ok {
			if override.Title != "" {
				meta.Title = override.Title
			}
			if override.Performer != "" {
				meta.Performer = override.Performer
			}
		}
	}
	s.recordDownloadedFile(track.SavePath, meta)
}

func (s *DownloadSession) recordDownloadedFile(path string, meta AudioMeta) {
	if s == nil || strings.TrimSpace(path) == "" {
		return
	}
	if normalized := normalizeTelegramFormat(meta.Format); normalized != "" {
		meta.Format = normalized
	}
	s.LastDownloadedPaths = append(s.LastDownloadedPaths, path)
	s.downloadedMetaMu.Lock()
	s.DownloadedMeta[path] = meta
	s.downloadedMetaMu.Unlock()
}

func (s *DownloadSession) getDownloadedMeta(path string) (AudioMeta, bool) {
	if s == nil {
		return AudioMeta{}, false
	}
	s.downloadedMetaMu.Lock()
	defer s.downloadedMetaMu.Unlock()
	meta, ok := s.DownloadedMeta[path]
	return meta, ok
}

// downloadedTrackIDs lists the tracks of LastDownloadedPaths.
func (s *DownloadSession) downloadedTrackIDs() []string {
	ids := make([]string, 0, len(s.LastDownloadedPaths))
	for _, path := range s.LastDownloadedPaths {
		if meta, ok := s.getDownloadedMeta(path); ok {
			ids = append(ids, meta.TrackID)
		}
	}
	return ids
}

func (s *DownloadSession) clearDownloadState() {
	if s == nil {
		return
	}
	s.LastDownloadedPaths = nil
	s.downloadedMetaMu.Lock()
	s.DownloadedMeta = make(map[string]AudioMeta)
	s.downloadedMetaMu.Unlock()
}

// setArtworkSource notes which URL the artwork file at path came from.
func (s *DownloadSession) setArtworkSource(path string, source string) {
	if s.artworkSources == nil {
		s.artworkSources = make(map[string]string)
	}
	s.artworkSources[path] = source
}

// shouldReuseArtwork is shouldReuseExistingFiles for an artwork file, which
// this session may have written for another album with the same name.
func (s *DownloadSession) shouldReuseArtwork(path string, source string) bool {
	known, written := s.artworkSources[path]
	return s.shouldReuseExistingFiles() && (!written || known == source)
}

// artworkID tells the artwork files of different albums at one path apart.
func (s *DownloadSession) artworkID(path string) string {
	return path + "\n" + s.artworkSources[path]
}

func animatedArtworkKey(folder string, squareSource string, tallSource string) string {
	return folder + "\n" + squareSource + "\n" + tallSource
}

// markAnimatedArtworkLoaded keeps the animated artwork of an album from being
// downloaded again for its next song.
func (s *DownloadSession) markAnimatedArtworkLoaded(key string) {
	if s.animatedArtwork == nil {
		s.animatedArtwork = make(map[string]bool)
	}
	s.animatedArtwork[key] = true
}

func (s *DownloadSession) shouldDownloadStaticCover() bool {
	if s == nil {
		return true
	}
	return s.StaticCoverDownload
}

func (s *DownloadSession) shouldReuseExistingFiles() bool {
	if s == nil {
		return true
	}
	return !s.ForceRedownload
}

type telegramCacheFile struct {
	Version   int                       `json:"version"`
	Items     map[string]CachedAudio    `json:"items"`
	Documents map[string]CachedDocument `json:"documents,omitempty"`
	Videos    map[string]CachedVideo    `json:"videos,omitempty"`
}
