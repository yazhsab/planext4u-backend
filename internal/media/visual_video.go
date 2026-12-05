package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/platform/readiness"
)

type LocalVisualProcessor struct {
	store           ProcessingObjectStore
	ffmpeg, ffprobe string
}

// NewVisualProcessor uses actual bounded codecs. Empty binary paths permit
// sanitized images; video remains unavailable until both binaries are ready.
func NewVisualProcessor(store ProcessingObjectStore, ffmpegPath, ffprobePath string) (*LocalVisualProcessor, error) {
	if store == nil || (ffmpegPath == "") != (ffprobePath == "") {
		return nil, ErrInvalidRequest
	}
	if ffmpegPath != "" && (!validVisualBinary(ffmpegPath) || !validVisualBinary(ffprobePath)) {
		return nil, ErrInvalidRequest
	}
	return &LocalVisualProcessor{store: store, ffmpeg: ffmpegPath, ffprobe: ffprobePath}, nil
}
func validVisualBinary(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	stat, err := os.Stat(path)
	return err == nil && stat.Mode().IsRegular() && stat.Mode().Perm()&0111 != 0
}

// Ready verifies configured codecs without reading a user-controlled path.
func (p *LocalVisualProcessor) Ready(ctx context.Context) error {
	if p.ffmpeg == "" || p.ffprobe == "" {
		return ErrDependency
	}
	for _, check := range p.CodecReadinessChecks() {
		if err := check.Run(ctx); err != nil {
			return err
		}
	}
	return nil
}

// CodecReadinessChecks exposes independent checks so the service can schedule
// codec processes within the same budget as its storage and database probes.
func (p *LocalVisualProcessor) CodecReadinessChecks() []readiness.Check {
	tools := []struct {
		name, path, prefix string
		args               []string
	}{
		{"ffmpeg version", p.ffmpeg, "ffmpeg version", []string{"-version"}},
		{"ffprobe version", p.ffprobe, "ffprobe version", []string{"-version"}},
		{"H.264 encoder", p.ffmpeg, "Encoder libx264 ", []string{"-hide_banner", "-h", "encoder=libx264"}},
		{"AAC encoder", p.ffmpeg, "Encoder aac ", []string{"-hide_banner", "-h", "encoder=aac"}},
	}
	checks := make([]readiness.Check, 0, len(tools))
	for _, tool := range tools {
		checks = append(checks, readiness.Check{Name: tool.name, Run: func(ctx context.Context) error {
			output, err := runVisualCommand(ctx, tool.path, tool.args...)
			if err != nil || !strings.HasPrefix(string(output), tool.prefix) {
				return ErrDependency
			}
			return nil
		}})
	}
	return checks
}

func (p *LocalVisualProcessor) ProcessVisual(ctx context.Context, key string, purpose Purpose) (ProcessedVisual, error) {
	if purpose == PurposeSocialVideo {
		return p.processVideo(ctx, key)
	}
	return ProcessPrivateImage(ctx, p.store, key, purpose)
}

func (p *LocalVisualProcessor) processVideo(ctx context.Context, key string) (ProcessedVisual, error) {
	if !validObjectKey(key) || p.ffmpeg == "" || p.ffprobe == "" {
		return ProcessedVisual{}, ErrDependency
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	input, err := p.store.ReadForProcessing(ctx, key, 100<<20)
	if err != nil {
		return ProcessedVisual{}, ErrDependency
	}
	// Force the MOV/MP4 demuxer; never auto-detect playlists, concat scripts or
	// arbitrary file-reader formats based on uploaded bytes.
	if len(input) < 12 || string(input[4:8]) != "ftyp" {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	directory, err := os.MkdirTemp("", "p4u-visual-")
	if err != nil {
		return ProcessedVisual{}, ErrDependency
	}
	defer func() { _ = os.RemoveAll(directory) }()
	inputPath, outputPath := filepath.Join(directory, "source.mp4"), filepath.Join(directory, "sanitized.mp4")
	if err = os.WriteFile(inputPath, input, 0600); err != nil {
		return ProcessedVisual{}, ErrDependency
	}
	before, err := p.probe(ctx, inputPath)
	if err != nil {
		if ctx.Err() != nil {
			return ProcessedVisual{}, ctx.Err()
		}
		return ProcessedVisual{}, ErrInvalidRequest
	}
	if before.Width > 8192 || before.Height > 8192 || int64(before.Width)*int64(before.Height) > 40000000 {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	_, err = runVisualCommand(ctx, p.ffmpeg,
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-threads", "2", "-filter_threads", "1",
		"-protocol_whitelist", "file,pipe", "-f", "mov", "-enable_drefs", "0", "-use_absolute_path", "0", "-i", inputPath,
		"-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
		"-vf", `scale=min(1280\,iw):min(1280\,ih):force_original_aspect_ratio=decrease:force_divisible_by=2`,
		"-c:v", "libx264", "-profile:v", "baseline", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-crf", "26", "-threads", "2",
		"-maxrate", "4M", "-bufsize", "8M", "-c:a", "aac", "-ac", "2", "-ar", "48000", "-b:a", "128k",
		"-fflags", "+bitexact", "-flags:v", "+bitexact", "-flags:a", "+bitexact", "-metadata", "creation_time=", "-metadata", "comment=",
		"-t", "120", "-fs", "104857600", "-max_muxing_queue_size", "1024", "-movflags", "+faststart", "-f", "mp4", outputPath)
	if err != nil {
		return ProcessedVisual{}, ErrDependency
	}
	after, err := p.probe(ctx, outputPath)
	if err != nil || after.Width > 1280 || after.Height > 1280 || after.Width%2 != 0 || after.Height%2 != 0 {
		return ProcessedVisual{}, ErrDependency
	}
	file, err := os.Open(outputPath)
	if err != nil {
		return ProcessedVisual{}, ErrDependency
	}
	defer file.Close()
	output, err := io.ReadAll(io.LimitReader(file, (100<<20)+1))
	if err != nil || len(output) == 0 || len(output) > 100<<20 {
		return ProcessedVisual{}, ErrDependency
	}
	digest := sha256.Sum256(output)
	checksum := hex.EncodeToString(digest[:])
	target := key + "/" + VisualProcessingVersion + "/" + checksum
	if err = p.store.ReplaceProcessed(ctx, target, "video/mp4", output); err != nil {
		return ProcessedVisual{}, ErrDependency
	}
	return ProcessedVisual{ObjectKey: target, ContentType: "video/mp4", SizeBytes: int64(len(output)), SHA256: checksum, Width: after.Width, Height: after.Height, DurationMS: after.DurationMS}, nil
}

type videoProbe struct {
	Width, Height int
	DurationMS    int64
}

func (p *LocalVisualProcessor) probe(ctx context.Context, path string) (videoProbe, error) {
	output, err := runVisualCommand(ctx, p.ffprobe, "-v", "error", "-protocol_whitelist", "file,pipe", "-f", "mov", "-enable_drefs", "0", "-use_absolute_path", "0", "-select_streams", "v:0", "-show_entries", "stream=width,height:format=duration", "-of", "json", path)
	if err != nil {
		return videoProbe{}, err
	}
	var response struct {
		Streams []struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Programs     []json.RawMessage `json:"programs"`
		StreamGroups []json.RawMessage `json:"stream_groups"`
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&response) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(response.Streams) != 1 {
		return videoProbe{}, ErrDependency
	}
	duration, err := strconv.ParseFloat(response.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 || duration > 120.001 || response.Streams[0].Width < 1 || response.Streams[0].Height < 1 {
		return videoProbe{}, ErrDependency
	}
	return videoProbe{Width: response.Streams[0].Width, Height: response.Streams[0].Height, DurationMS: int64(math.Ceil(duration * 1000))}, nil
}

type boundedVisualOutput struct {
	bytes.Buffer
	limit int
}

func (w *boundedVisualOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.Len() {
		return 0, errors.New("visual tool output exceeded limit")
	}
	return w.Buffer.Write(p)
}
func runVisualCommand(ctx context.Context, binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	command.WaitDelay = 2 * time.Second
	stdout, stderr := &boundedVisualOutput{limit: 16384}, &boundedVisualOutput{limit: 16384}
	command.Stdout, command.Stderr = stdout, stderr
	// Do not expose server paths or untrusted metadata from tool diagnostics.
	if err := command.Run(); err != nil {
		return nil, ErrDependency
	}
	return append([]byte(nil), stdout.Bytes()...), nil
}
