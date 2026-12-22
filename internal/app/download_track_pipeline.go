package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	apputils "github.com/wuuduf/applemusic-telegram-bot/utils"
	"github.com/wuuduf/applemusic-telegram-bot/utils/lyrics"
	"github.com/wuuduf/applemusic-telegram-bot/utils/runv2"
	"github.com/wuuduf/applemusic-telegram-bot/utils/runv3"
	"github.com/wuuduf/applemusic-telegram-bot/utils/structs"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

type trackDownloadContext struct {
	session                *DownloadSession
	cfg                    *structs.ConfigSet
	track                  *task.Track
	token                  string
	mediaUserToken         string
	localizedMetadata      localizedTrackMetadata
	localizedLookupContext context.Context
	cancelLocalizedLookups context.CancelFunc

	needDlAacLc       bool
	actualFormat      string
	quality           string
	tagString         string
	lrc               string
	trackPath         string
	partialPath       string // where the track is written until it is tagged
	convertedPath     string
	conversionEnabled bool
	considerConverted bool
}

func (ctx *trackDownloadContext) sourceFormat() string {
	switch {
	case ctx == nil:
		return defaultTelegramFormat
	case ctx.session != nil && ctx.session.DlAtmos:
		return telegramFormatAtmos
	case ctx != nil && (ctx.session != nil && ctx.session.DlAac || ctx.needDlAacLc):
		return telegramFormatAac
	default:
		return telegramFormatAlac
	}
}

func (ctx *trackDownloadContext) recordedFormat() string {
	if ctx == nil || ctx.track == nil {
		return defaultTelegramFormat
	}
	path := strings.TrimSpace(ctx.track.SavePath)
	if path == "" {
		path = strings.TrimSpace(ctx.trackPath)
	}
	return inferTelegramAudioFormatFromPath(path, ctx.sourceFormat())
}

func ripTrack(session *DownloadSession, track *task.Track, token string, mediaUserToken string) {
	if session == nil || track == nil {
		return
	}
	cfg := &session.Config
	session.Counter.Total++
	fmt.Printf("Track %d of %d: %s\n", track.TaskNum, track.TaskTotal, track.Type)
	if track.PreType == "playlists" && cfg.UseSongInfoForPlaylist {
		track.GetAlbumData(token)
	}
	if track.Type == "music-videos" {
		handleTrackMusicVideoStage(session, track, token, mediaUserToken)
		return
	}

	ctx, ok := resolveTrackDownloadContextStage(session, track, token, mediaUserToken)
	if !ok {
		return
	}
	if ctx.cancelLocalizedLookups != nil {
		defer ctx.cancelLocalizedLookups()
	}
	if handleTrackReuseStage(ctx) {
		return
	}
	resolveTrackLocalizedMetadataStage(ctx)
	ctx.partialPath = apputils.NewPartialPath(ctx.trackPath)
	defer os.Remove(ctx.partialPath)
	if !downloadTrackMediaStage(ctx) {
		return
	}
	if !postProcessTrackStage(ctx) {
		return
	}
	finishTrackDownloadStage(ctx)
}

func handleTrackMusicVideoStage(session *DownloadSession, track *task.Track, token string, mediaUserToken string) {
	if len(mediaUserToken) <= 50 {
		fmt.Println("Invalid media-user-token")
		session.Counter.Error++
		session.SkippedVideos++
		return
	}
	if _, err := exec.LookPath("mp4decrypt"); err != nil {
		fmt.Println("mp4decrypt is not found.")
		session.Counter.Error++
		session.SkippedVideos++
		return
	}
	if _, err := os.Stat(track.SaveDir); os.IsNotExist(err) {
		if err := os.MkdirAll(track.SaveDir, 0o755); err != nil {
			fmt.Println("Failed to prepare MV save directory.")
			session.Counter.Error++
			return
		}
	}
	if _, err := os.Stat(track.SaveDir); err != nil {
		fmt.Println("Failed to prepare MV save directory.")
		session.Counter.Error++
		return
	}
	if err := mvDownloader(session, track.ID, track.SaveDir, token, track.Storefront, mediaUserToken, track, "", "", ""); err != nil {
		fmt.Println("⚠ Failed to dl MV:", err)
		session.Counter.Error++
		return
	}
	session.Counter.Success++
}

func resolveTrackDownloadContextStage(session *DownloadSession, track *task.Track, token string, mediaUserToken string) (*trackDownloadContext, bool) {
	cfg := &session.Config
	ctx := &trackDownloadContext{
		session:        session,
		cfg:            cfg,
		track:          track,
		token:          token,
		mediaUserToken: mediaUserToken,
	}

	needDlAacLc := session.DlAac && cfg.AacType == "aac-lc"
	if track.WebM3u8 == "" && !needDlAacLc {
		if session.DlAtmos {
			fmt.Println("Unavailable")
			session.countUnavailable(track, true)
			return nil, false
		}
		fmt.Println("Unavailable, trying to dl aac-lc")
		needDlAacLc = true
	}
	ctx.needDlAacLc = needDlAacLc

	needCheck := false
	if cfg.GetM3u8Mode == "all" {
		needCheck = true
	} else if cfg.GetM3u8Mode == "hires" && contains(track.Resp.Attributes.AudioTraits, "hi-res-lossless") {
		needCheck = true
	}
	if needCheck && !ctx.needDlAacLc {
		enhancedHLS, _ := checkM3u8(session, track.ID, "song")
		if strings.HasSuffix(enhancedHLS, ".m3u8") {
			track.DeviceM3u8 = enhancedHLS
			track.M3u8 = enhancedHLS
		}
	}

	if strings.Contains(cfg.SongFileFormat, "Quality") {
		if session.DlAtmos {
			ctx.quality = fmt.Sprintf("%dKbps", cfg.AtmosMax-2000)
		} else if ctx.needDlAacLc {
			ctx.quality = "256Kbps"
		} else {
			var err error
			_, ctx.quality, err = extractMedia(session, track.M3u8, true)
			if err != nil {
				fmt.Println("Failed to extract quality from manifest.\n", err)
				if errors.Is(err, errNoCodecFound) {
					session.countUnavailable(track, true)
				} else {
					session.Counter.Error++
				}
				return nil, false
			}
		}
	}
	track.Quality = ctx.quality

	tagParts := []string{}
	if track.Resp.Attributes.IsAppleDigitalMaster && cfg.AppleMasterChoice != "" {
		tagParts = append(tagParts, cfg.AppleMasterChoice)
	}
	if track.Resp.Attributes.ContentRating == "explicit" && cfg.ExplicitChoice != "" {
		tagParts = append(tagParts, cfg.ExplicitChoice)
	}
	if track.Resp.Attributes.ContentRating == "clean" && cfg.CleanChoice != "" {
		tagParts = append(tagParts, cfg.CleanChoice)
	}
	ctx.tagString = strings.Join(tagParts, " ")

	songName := strings.NewReplacer(
		"{SongId}", track.ID,
		"{SongNumer}", fmt.Sprintf("%02d", track.TaskNum),
		"{SongName}", LimitStringWithConfig(cfg, track.Resp.Attributes.Name),
		"{ArtistName}", LimitStringWithConfig(cfg, track.Resp.Attributes.ArtistName),
		"{DiscNumber}", fmt.Sprintf("%0d", track.Resp.Attributes.DiscNumber),
		"{TrackNumber}", fmt.Sprintf("%0d", track.Resp.Attributes.TrackNumber),
		"{Quality}", ctx.quality,
		"{Tag}", ctx.tagString,
		"{Codec}", track.Codec,
	).Replace(cfg.SongFileFormat)
	if aacType := normalizeTelegramAACType(cfg.AacType); session.DlAac && !ctx.needDlAacLc && (aacType == "aac-binaural" || aacType == "aac-downmix") {
		// These are different mixes of the song. They need a file name of
		// their own, or a stereo file downloaded earlier would be reused.
		songName += " (" + strings.TrimPrefix(aacType, "aac-") + ")"
	}
	fmt.Println(songName)
	filename := fmt.Sprintf("%s.m4a", forbiddenNames.ReplaceAllString(songName, "_"))
	track.SaveName = filename
	ctx.trackPath = filepath.Join(track.SaveDir, track.SaveName)
	lrcFilename := fmt.Sprintf("%s.%s", forbiddenNames.ReplaceAllString(songName, "_"), cfg.LrcFormat)

	ctx.conversionEnabled = cfg.ConvertAfterDownload &&
		cfg.ConvertFormat != "" &&
		strings.ToLower(cfg.ConvertFormat) != "copy"
	if ctx.conversionEnabled {
		ctx.convertedPath = strings.TrimSuffix(ctx.trackPath, filepath.Ext(ctx.trackPath)) + "." + strings.ToLower(cfg.ConvertFormat)
		if !cfg.ConvertKeepOriginal {
			ctx.considerConverted = true
		}
	}
	switch {
	case ctx.conversionEnabled && strings.EqualFold(cfg.ConvertFormat, telegramFormatFlac):
		ctx.actualFormat = telegramFormatFlac
	case session.DlAtmos:
		ctx.actualFormat = telegramFormatAtmos
	case session.DlAac || ctx.needDlAacLc:
		ctx.actualFormat = telegramFormatAac
	default:
		ctx.actualFormat = telegramFormatAlac
	}
	if strings.TrimSpace(cfg.MetadataStorefront) != "" {
		ctx.localizedLookupContext, ctx.cancelLocalizedLookups = newMetadataStorefrontLookupContext(session.downloadContext())
		ctx.localizedMetadata.SongIDs = make(map[string]string)
	}

	if cfg.EmbedLrc || cfg.SaveLrcFile {
		var lrcStr string
		var err error
		if strings.TrimSpace(cfg.MetadataStorefront) != "" {
			lyricsLookup := func(lookupCtx context.Context, storefront, _, _, _, _, authToken, userToken string) (string, error) {
				return fetchLyricsForMetadataStorefront(
					lookupCtx, storefront, localizedMetadataSourceFromTrack(&track.Resp),
					track.Storefront, cfg, authToken, userToken, ctx.localizedMetadata.SongIDs,
				)
			}
			lrcStr, err = resolveLocalizedLyrics(ctx.localizedLookupContext, track.ID, track.Storefront, cfg, token, mediaUserToken, lyricsLookup)
		} else {
			lrcStr, err = lyrics.GetWithContext(session.downloadContext(), track.Storefront, track.ID, cfg.LrcType, cfg.Language, cfg.LrcFormat, token, mediaUserToken)
		}
		if err != nil {
			fmt.Println(err)
		} else {
			if cfg.SaveLrcFile {
				if err := writeLyrics(track.SaveDir, lrcFilename, lrcStr); err != nil {
					fmt.Printf("Failed to write lyrics")
				}
			}
			if cfg.EmbedLrc {
				ctx.lrc = lrcStr
			}
		}
	}

	return ctx, true
}

func resolveTrackLocalizedMetadataStage(ctx *trackDownloadContext) {
	if ctx == nil || ctx.session == nil || ctx.track == nil || ctx.cfg == nil || strings.TrimSpace(ctx.cfg.MetadataStorefront) == "" {
		return
	}
	lookupCtx := ctx.localizedLookupContext
	if lookupCtx == nil {
		var cancel context.CancelFunc
		lookupCtx, cancel = newMetadataStorefrontLookupContext(ctx.session.downloadContext())
		defer cancel()
	}
	sourceMetadata := localizedMetadataSourceFromTrack(&ctx.track.Resp)
	localized, _ := resolveLocalizedSongMetadata(
		lookupCtx, sourceMetadata, ctx.track.Storefront, ctx.cfg, ctx.token, fetchLocalizedSongMetadata,
	)
	mergeLocalizedTrackMetadata(&localized, localizedTrackMetadata{SongIDs: ctx.localizedMetadata.SongIDs})
	ctx.localizedMetadata = localized
}

func handleTrackReuseStage(ctx *trackDownloadContext) bool {
	if !ctx.session.shouldReuseExistingFiles() {
		return false
	}

	existsOriginal, err := fileExistsNonEmpty(ctx.trackPath)
	if err != nil {
		fmt.Println("Failed to check if track exists.")
	}
	if existsOriginal {
		fmt.Println("Track already exists locally.")
		ctx.track.SavePath = ctx.trackPath
		ctx.track.SaveName = filepath.Base(ctx.trackPath)
		if ctx.conversionEnabled {
			if ctx.considerConverted {
				existsConverted, err2 := fileExistsNonEmpty(ctx.convertedPath)
				if err2 == nil && existsConverted {
					ctx.track.SavePath = ctx.convertedPath
					ctx.track.SaveName = filepath.Base(ctx.convertedPath)
				} else {
					convertIfNeeded(ctx.session, ctx.track, ctx.lrc)
				}
			} else {
				convertIfNeeded(ctx.session, ctx.track, ctx.lrc)
			}
		}
		ctx.session.recordDownloadedTrack(ctx.track, ctx.recordedFormat())
		ctx.session.Counter.Success++
		ctx.session.OkDict[ctx.track.PreID] = append(ctx.session.OkDict[ctx.track.PreID], ctx.track.TaskNum)
		return true
	}

	if ctx.considerConverted {
		existsConverted, err2 := fileExistsNonEmpty(ctx.convertedPath)
		if err2 == nil && existsConverted {
			fmt.Println("Converted track already exists locally.")
			ctx.track.SavePath = ctx.convertedPath
			ctx.track.SaveName = filepath.Base(ctx.convertedPath)
			ctx.session.recordDownloadedTrack(ctx.track, ctx.recordedFormat())
			ctx.session.Counter.Success++
			ctx.session.OkDict[ctx.track.PreID] = append(ctx.session.OkDict[ctx.track.PreID], ctx.track.TaskNum)
			return true
		}
	}

	return false
}

func downloadTrackMediaStage(ctx *trackDownloadContext) bool {
	if ctx.needDlAacLc {
		if len(ctx.mediaUserToken) <= 50 {
			fmt.Println("Invalid media-user-token")
			ctx.session.Counter.Error++
			return false
		}
		if _, err := runv3.RunWithContext(ctx.session.downloadContext(), ctx.track.ID, ctx.partialPath, ctx.token, ctx.mediaUserToken, false, "", ctx.session.ActiveProgress); err != nil {
			fmt.Println("Failed to dl aac-lc:", err)
			if errors.Is(err, runv3.ErrUnavailable) {
				ctx.session.countUnavailable(ctx.track, errors.Is(err, runv3.ErrNotOffered))
				return false
			}
			ctx.session.Counter.Error++
			return false
		}
		return true
	}

	trackM3U8URL, _, err := extractMedia(ctx.session, ctx.track.M3u8, false)
	if err != nil {
		fmt.Println("⚠ Failed to extract info from manifest:", err)
		ctx.session.countUnavailable(ctx.track, errors.Is(err, errNoCodecFound))
		return false
	}
	if err := runv2.RunWithContext(ctx.session.downloadContext(), ctx.track.ID, trackM3U8URL, ctx.partialPath, ctx.session.Config, ctx.session.ActiveProgress); err != nil {
		fmt.Println("Failed to run v2:", err)
		ctx.session.Counter.Error++
		return false
	}
	return true
}

func postProcessTrackStage(ctx *trackDownloadContext) bool {
	tags := []string{
		"tool=",
		"artist=AppleMusic",
	}
	if ctx.cfg.EmbedCover {
		if ctx.session.shouldDownloadStaticCover() && (strings.Contains(ctx.track.PreID, "pl.") || strings.Contains(ctx.track.PreID, "ra.")) && ctx.cfg.DlAlbumcoverForPlaylist {
			var err error
			ctx.track.CoverPath, err = writeCoverWithConfig(ctx.track.SaveDir, ctx.track.ID, ctx.track.Resp.Attributes.Artwork.URL, ctx.cfg)
			if err != nil {
				fmt.Println("Failed to write cover.")
			}
		}
		coverPath := strings.TrimSpace(ctx.track.CoverPath)
		if coverPath != "" {
			if _, statErr := os.Stat(coverPath); statErr != nil {
				// 共享封面文件可能已被磁盘配额清理器删除（大专辑下载中途触发清理时）。
				// 此时重新从 artwork URL 抓取到临时位置，嵌入后清理。
				artworkURL := ctx.track.Resp.Attributes.Artwork.URL
				if artworkURL == "" {
					fmt.Printf("Cover file missing (%s) and no artwork URL available for track %s; skipping cover.\n", coverPath, ctx.track.ID)
				} else {
					fmt.Printf("Cover file missing (%s); re-fetching from artwork URL for track %s.\n", coverPath, ctx.track.ID)
					tmpCoverPath, fetchErr := fetchCoverToTempFile(artworkURL, ctx.cfg)
					if fetchErr != nil {
						fmt.Println("Failed to re-fetch cover:", fetchErr)
					} else {
						ctx.track.CoverPath = tmpCoverPath
						defer func() {
							_ = os.Remove(tmpCoverPath)
							_ = os.RemoveAll(filepath.Dir(tmpCoverPath))
						}()
					}
				}
			}
		}
		if strings.TrimSpace(ctx.track.CoverPath) != "" {
			tags = append(tags, fmt.Sprintf("cover=%s", ctx.track.CoverPath))
		}
	}
	if _, err := runMP4BoxWithTags(ctx.session.downloadContext(), tags, ctx.partialPath); err != nil {
		fmt.Printf("Embed failed: %v\n", err)
		ctx.session.Counter.Error++
		return false
	}
	if strings.TrimSpace(ctx.track.CoverPath) != "" && (strings.Contains(ctx.track.PreID, "pl.") || strings.Contains(ctx.track.PreID, "ra.")) && ctx.cfg.DlAlbumcoverForPlaylist {
		if err := os.Remove(ctx.track.CoverPath); err != nil {
			fmt.Printf("Error deleting file: %s\n", ctx.track.CoverPath)
		}
	}
	ctx.track.SavePath = ctx.partialPath
	if err := writeMP4TagsWithMetadata(ctx.track, ctx.lrc, ctx.cfg, ctx.localizedMetadata); err != nil {
		fmt.Println("⚠ Failed to write tags in media:", err)
	}
	ctx.track.SavePath = ""
	if err := apputils.CommitPartialFile(ctx.partialPath, ctx.trackPath); err != nil {
		fmt.Println("Failed to save track:", err)
		ctx.session.Counter.Error++
		return false
	}
	ctx.track.SavePath = ctx.trackPath
	convertIfNeeded(ctx.session, ctx.track, ctx.lrc)
	return true
}

// fetchCoverToTempFile 将 artwork URL 下载为临时封面文件，返回其路径。
// 用于共享封面文件已被磁盘配额清理器删除的场景：重新抓取到临时位置，
// 嵌入封面后由调用方负责清理（Remove + RemoveAll 所在目录）。
func fetchCoverToTempFile(artworkURL string, cfg *structs.ConfigSet) (string, error) {
	tmpDir, err := os.MkdirTemp("", "amdl-cover-*")
	if err != nil {
		return "", err
	}
	covPath, err := writeCoverWithConfig(tmpDir, "cover", artworkURL, cfg)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return covPath, nil
}

func finishTrackDownloadStage(ctx *trackDownloadContext) {
	ctx.session.recordDownloadedTrack(ctx.track, ctx.recordedFormat())
	ctx.session.Counter.Success++
	ctx.session.OkDict[ctx.track.PreID] = append(ctx.session.OkDict[ctx.track.PreID], ctx.track.TaskNum)
}
