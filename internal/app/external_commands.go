package app

import (
	"context"
	"os"
	"strings"

	apputils "github.com/wuuduf/applemusic-telegram-bot/utils"
	"github.com/wuuduf/applemusic-telegram-bot/utils/cmdrunner"
)

// ffmpegBinary is the ffmpeg to run: the configured ffmpeg-path, or "ffmpeg"
// from PATH.
func ffmpegBinary() string {
	return Config.FFmpegPathOrDefault()
}

func runExternalCommand(ctx context.Context, name string, args ...string) (cmdrunner.Result, error) {
	return runExternalCommandWithOptions(ctx, cmdrunner.RunOptions{}, name, args...)
}

// runLongExternalCommand is for work that depends on the size of the media or
// on the network; see cmdrunner.RunOptions.Long.
func runLongExternalCommand(ctx context.Context, name string, args ...string) (cmdrunner.Result, error) {
	return runExternalCommandWithOptions(ctx, cmdrunner.RunOptions{Long: true}, name, args...)
}

func runExternalCommandWithOptions(ctx context.Context, opts cmdrunner.RunOptions, name string, args ...string) (cmdrunner.Result, error) {
	result, err := cmdrunner.RunWithOptions(ctx, name, args, opts)
	if cmdrunner.IsTimeout(err) {
		appRuntimeMetrics.recordExternalCommandTimeout()
	}
	return result, err
}

// writeFFmpegOutput runs ffmpeg and stores its output at outputPath only once
// it has finished. args must not include the output path.
func writeFFmpegOutput(ctx context.Context, ffmpeg string, outputPath string, args ...string) error {
	partialPath := apputils.NewPartialPath(outputPath)
	defer os.Remove(partialPath)
	if _, err := runLongExternalCommand(ctx, ffmpeg, append(args, partialPath)...); err != nil {
		return err
	}
	return apputils.CommitPartialFile(partialPath, outputPath)
}

func runMP4BoxWithTags(ctx context.Context, tags []string, args ...string) (cmdrunner.Result, error) {
	if len(tags) == 0 {
		return runLongExternalCommand(ctx, "MP4Box", args...)
	}
	tagFile, err := os.CreateTemp("", "mp4box-itags-*.txt")
	if err != nil {
		return cmdrunner.Result{}, err
	}
	tagPath := tagFile.Name()
	defer os.Remove(tagPath)
	lines := make([]string, len(tags))
	for i, tag := range tags {
		lines[i] = mp4TagLine(tag)
	}
	if _, err := tagFile.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		_ = tagFile.Close()
		return cmdrunner.Result{}, err
	}
	if err := tagFile.Close(); err != nil {
		return cmdrunner.Result{}, err
	}
	mp4Args := append([]string{"-itags", tagPath}, args...)
	return runLongExternalCommand(ctx, "MP4Box", mp4Args...)
}

// mp4TagLineBreaks turns line breaks into spaces. MP4Box reads -itags one
// tag per line, so a line break inside a catalog value (a multi-line
// copyright, say) would cut the value short and start a new tag line.
var mp4TagLineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\u2028", " ", "\u2029", " ")

func mp4TagLine(tag string) string {
	return mp4TagLineBreaks.Replace(tag)
}
