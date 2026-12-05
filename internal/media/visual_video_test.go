package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type visualTestObject struct {
	data []byte
	kind string
}
type visualTestStore struct {
	mu      sync.Mutex
	objects map[string]visualTestObject
}

func (s *visualTestStore) Inspect(_ context.Context, key string) (ObjectMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.objects[key]
	if !ok {
		return ObjectMetadata{}, ErrNotFound
	}
	digest := sha256.Sum256(value.data)
	return ObjectMetadata{ContentType: value.kind, SizeBytes: int64(len(value.data)), SHA256: hex.EncodeToString(digest[:])}, nil
}
func (s *visualTestStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}
func (s *visualTestStore) ReadForProcessing(ctx context.Context, key string, max int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	if int64(len(value.data)) > max {
		return nil, ErrInvalidRequest
	}
	return append([]byte(nil), value.data...), nil
}
func (s *visualTestStore) ReplaceProcessed(_ context.Context, key, kind string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous, exists := s.objects[key]; exists {
		if previous.kind != kind || !bytes.Equal(previous.data, data) {
			return ErrConflict
		}
		return nil
	}
	s.objects[key] = visualTestObject{data: append([]byte(nil), data...), kind: kind}
	return nil
}

func visualCodecBinaries(t *testing.T) (string, string) {
	t.Helper()
	locate := func(env, tool string) string {
		if value := os.Getenv(env); value != "" {
			return value
		}
		path, _ := exec.LookPath(tool)
		return path
	}
	ffmpeg, ffprobe := locate("MEDIA_FFMPEG_PATH", "ffmpeg"), locate("MEDIA_FFPROBE_PATH", "ffprobe")
	if ffmpeg == "" || ffprobe == "" {
		if os.Getenv("MEDIA_CODEC_TEST_REQUIRED") == "1" {
			t.Fatal("actual ffmpeg/ffprobe binaries are required")
		}
		t.Skip("set MEDIA_FFMPEG_PATH/MEDIA_FFPROBE_PATH or install actual codecs")
	}
	return ffmpeg, ffprobe
}

func TestLocalVisualProcessorActualMP4SanitizationAndAsyncRestart(t *testing.T) {
	ffmpeg, ffprobe := visualCodecBinaries(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	inputPath := filepath.Join(t.TempDir(), "actual-source.mp4")
	// A one-minute 1080p source exercises the real CPU path. Request completion
	// must remain fast regardless of the duration of the queued transcode.
	_, err := runVisualCommand(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "color=c=black:s=1920x1080:r=15", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "60", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-metadata", "comment=PRIVATE_GPS_COORDINATES", "-metadata", "location=+13.0827+080.2707/", "-movflags", "+faststart", inputPath)
	if err != nil {
		t.Fatal(err)
	}
	input, err := os.ReadFile(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	store := &visualTestStore{objects: map[string]visualTestObject{}}
	repo := NewMemoryRepository()
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	service, err := NewService(repo, fakeSigner{}, store, &fakeScanner{result: ScanResult{Clean: true}}, time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewVisualProcessor(store, ffmpeg, ffprobe)
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.Ready(ctx); err != nil {
		t.Fatalf("actual codec readiness: %v", err)
	}
	digest := sha256.Sum256(input)
	grant, err := service.Presign(ctx, "tenant-actual-video", "IN", "owner-actual-video", PresignRequest{Purpose: PurposeSocialVideo, ContentType: "video/mp4", SizeBytes: int64(len(input)), SHA256: hex.EncodeToString(digest[:])})
	if err != nil {
		t.Fatal(err)
	}
	store.objects[grant.Asset.ObjectKey] = visualTestObject{data: input, kind: "video/mp4"}
	blocked := &blockedVisualProcessor{entered: make(chan struct{})}
	_ = service.SetVisualProcessor(blocked)
	started := time.Now()
	queued, err := service.Complete(ctx, grant.Asset.TenantID, grant.Asset.OwnerID, grant.Asset.ID)
	if err != nil || queued.State != StatePendingScan || time.Since(started) > time.Second {
		t.Fatalf("request ran slow processing: %+v %v", queued, err)
	}
	select {
	case <-blocked.entered:
		t.Fatal("request started an untracked processor")
	default:
	}
	// Reconstruct the runtime with only durable repository/object references.
	restarted, err := NewService(repo, fakeSigner{}, store, &fakeScanner{result: ScanResult{Clean: true}}, time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	_ = restarted.SetVisualProcessor(processor)
	started = time.Now()
	if count, err := restarted.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
		t.Fatalf("restart worker: %d %v", count, err)
	}
	t.Logf("actual 60s1080p transcode duration: %s", time.Since(started))
	asset, err := restarted.Get(ctx, grant.Asset.TenantID, grant.Asset.OwnerID, grant.Asset.ID)
	if err != nil || asset.State != StateReady || !sealedVisualAsset(asset) || asset.Width != 1280 || asset.Height != 720 || asset.DurationMS < 59000 || asset.DurationMS > 61000 || asset.ObjectKey == grant.Asset.ObjectKey {
		t.Fatalf("actual output receipt: %+v %v", asset, err)
	}
	output, err := store.ReadForProcessing(ctx, asset.ObjectKey, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	processedPath := filepath.Join(t.TempDir(), "actual-sanitized.mp4")
	if err = os.WriteFile(processedPath, output, 0600); err != nil {
		t.Fatal(err)
	}
	metadata, err := runVisualCommand(ctx, ffprobe, "-v", "error", "-show_entries", "format_tags:stream_tags", "-of", "json", processedPath)
	if err != nil || bytes.Contains(metadata, []byte("PRIVATE_GPS")) || bytes.Contains(metadata, []byte("location")) || bytes.Contains(metadata, []byte("creation_time")) {
		t.Fatalf("private video metadata survived: %s %v", metadata, err)
	}
	// Restoring the raw bytes using the original upload grant cannot modify the
	// sealed object referenced by the READY asset.
	store.objects[grant.Asset.ObjectKey] = visualTestObject{data: input, kind: "video/mp4"}
	sealed, err := store.ReadForProcessing(ctx, asset.ObjectKey, 100<<20)
	if err != nil || !bytes.Equal(sealed, output) {
		t.Fatal("upload replay replaced sanitized output")
	}
	if count, err := restarted.ProcessVisualJobs(ctx, 1); err != nil || count != 0 {
		t.Fatalf("completed work repeated: %d %v", count, err)
	}
	for _, bad := range [][]byte{[]byte("#EXTM3U\nfile:///etc/passwd"), []byte("ffconcat version 1.0\nfile /etc/passwd"), []byte("not an MP4")} {
		store.objects["tenants/test/bad"] = visualTestObject{data: bad, kind: "video/mp4"}
		if _, err := processor.ProcessVisual(ctx, "tenants/test/bad", PurposeSocialVideo); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("arbitrary reader format accepted: %v", err)
		}
	}
}

type blockedVisualProcessor struct{ entered chan struct{} }

func (p *blockedVisualProcessor) ProcessVisual(ctx context.Context, _ string, _ Purpose) (ProcessedVisual, error) {
	close(p.entered)
	<-ctx.Done()
	return ProcessedVisual{}, ctx.Err()
}

func TestVisualProcessorCancellationKillsGroupAndCleansWorkspace(t *testing.T) {
	t.Run("started-process-group", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "started-child.pid")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		finished := make(chan error, 1)
		// Invoke the installed shell directly: fixture files need no execute
		// permission, including in the production noexec temporary workspace.
		go func() {
			_, err := runVisualCommand(ctx, "/bin/sh", "-c", `sleep 30 & child=$!; printf '%s' "$child" > "$1"; wait`, "p4u-process-group-test", marker)
			finished <- err
		}()
		var childPID int
		deadline := time.Now().Add(3 * time.Second)
		for childPID == 0 && time.Now().Before(deadline) {
			if content, err := os.ReadFile(marker); err == nil {
				childPID, _ = strconv.Atoi(string(content))
			}
			if childPID == 0 {
				select {
				case err := <-finished:
					t.Fatalf("command exited before proving a live child: %v", err)
				case <-time.After(time.Millisecond):
				}
			}
		}
		if childPID <= 0 || syscall.Kill(childPID, 0) != nil {
			t.Fatalf("encoder process-group fixture did not start: child=%d", childPID)
		}
		defer func() { _ = syscall.Kill(childPID, syscall.SIGKILL) }()
		started := time.Now()
		cancel()
		select {
		case err := <-finished:
			if err == nil {
				t.Fatal("cancelled live command reported success")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled process group did not return")
		}
		deadline = time.Now().Add(3 * time.Second)
		for !visualTestProcessStopped(childPID) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !visualTestProcessStopped(childPID) {
			t.Fatalf("child %d survived process-group cancellation", childPID)
		}
		t.Logf("proved live child %d terminated after cancellation in %s", childPID, time.Since(started))
	})

	t.Run("actual-codec-workspace", func(t *testing.T) {
		ffmpeg, ffprobe := visualCodecBinaries(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		inputPath := filepath.Join(t.TempDir(), "actual-source.mp4")
		if _, err := runVisualCommand(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "color=c=black:s=1920x1080:r=15", "-t", "30", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-pix_fmt", "yuv420p", inputPath); err != nil {
			t.Fatalf("actual cancellation source: %v", err)
		}
		input, err := os.ReadFile(inputPath)
		if err != nil {
			t.Fatal(err)
		}
		workspace := t.TempDir()
		t.Setenv("TMPDIR", workspace)
		store := &visualTestStore{objects: map[string]visualTestObject{"tenants/test/source": {data: input, kind: "video/mp4"}}}
		processor, err := NewVisualProcessor(store, ffmpeg, ffprobe)
		if err != nil {
			t.Fatal(err)
		}
		if err = processor.Ready(ctx); err != nil {
			t.Fatalf("actual cancellation codec readiness: %v", err)
		}
		processingCtx, stop := context.WithCancel(ctx)
		defer stop()
		finished := make(chan error, 1)
		go func() {
			_, err := processor.ProcessVisual(processingCtx, "tenants/test/source", PurposeSocialVideo)
			finished <- err
		}()
		started := false
		deadline := time.Now().Add(3 * time.Second)
		for !started && time.Now().Before(deadline) {
			matches, err := filepath.Glob(filepath.Join(workspace, "p4u-visual-*", "source.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			started = len(matches) == 1
			if !started {
				select {
				case err := <-finished:
					t.Fatalf("processor exited before private workspace was observed: %v", err)
				case <-time.After(time.Millisecond):
				}
			}
		}
		if !started {
			t.Fatal("actual processor never created its private source workspace")
		}
		stop()
		select {
		case err := <-finished:
			if err == nil || errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("cancellation must remain retryable, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("actual codec did not stop after cancellation")
		}
		entries, err := os.ReadDir(workspace)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "p4u-visual-") {
				t.Fatal("cancelled processing leaked private temporary files")
			}
		}
	})
}

func visualTestProcessStopped(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	// Minimal containers may not reap an orphan immediately. A zombie has
	// terminated and cannot continue processing or access private files.
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err == nil {
			end := strings.LastIndexByte(string(stat), ')')
			return end >= 0 && strings.HasPrefix(string(stat[end+1:]), " Z ")
		}
	}
	return false
}

func TestVisualProcessorReadinessRejectsNonCodec(t *testing.T) {
	processor, err := NewVisualProcessor(&visualTestStore{}, "/bin/sh", "/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err = processor.Ready(ctx); err == nil {
		t.Fatal("non-codec executable passed readiness")
	}
}
