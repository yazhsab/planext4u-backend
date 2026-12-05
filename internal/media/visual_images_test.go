package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"strings"
	"testing"
)

type imageProcessingStore struct {
	source              []byte
	output              []byte
	target, contentType string
	writes              int
}

func (s *imageProcessingStore) ReadForProcessing(_ context.Context, _ string, max int64) ([]byte, error) {
	if int64(len(s.source)) > max {
		return nil, ErrInvalidRequest
	}
	return append([]byte{}, s.source...), nil
}
func (s *imageProcessingStore) ReplaceProcessed(_ context.Context, key, kind string, payload []byte) error {
	s.writes++
	s.target, s.contentType = key, kind
	s.output = append([]byte{}, payload...)
	return nil
}
func TestProcessPrivateImageUsesActualPixelsAndSealedMetadataFreeOutput(t *testing.T) {
	for _, format := range []string{"jpeg", "png", "webp"} {
		t.Run(format, func(t *testing.T) {
			var input bytes.Buffer
			photo := image.NewRGBA(image.Rect(0, 0, 3, 2))
			for x := 0; x < 3; x++ {
				for y := 0; y < 2; y++ {
					photo.Set(x, y, color.RGBA{R: 10, G: 90, B: 170, A: 255})
				}
			}
			var payload []byte
			switch format {
			case "jpeg":
				if err := jpeg.Encode(&input, photo, nil); err != nil {
					t.Fatal(err)
				}
				payload = input.Bytes()
				metadata := []byte("Exif\x00\x00PRIVATE_GPS_COORDINATES")
				chunk := append([]byte{0xff, 0xe1, byte((len(metadata) + 2) >> 8), byte(len(metadata) + 2)}, metadata...)
				payload = append(append(append([]byte{}, payload[:2]...), chunk...), payload[2:]...)
			case "png":
				if err := png.Encode(&input, photo); err != nil {
					t.Fatal(err)
				}
				payload = append(input.Bytes(), []byte("PRIVATE_GPS_COORDINATES")...)
			case "webp":
				var err error
				payload, err = os.ReadFile("testdata/avatar.webp")
				if err != nil {
					t.Fatal(err)
				}
			}
			store := &imageProcessingStore{source: payload}
			value, err := ProcessPrivateImage(context.Background(), store, "tenants/tenant/owners/owner/assets/asset", PurposeAvatar)
			width, height := 3, 2
			if format == "webp" {
				width, height = 1, 1
			}
			if err != nil || value.Width != width || value.Height != height || value.SizeBytes != int64(len(store.output)) || value.DurationMS != 0 {
				t.Fatalf("actual processing %+v %v", value, err)
			}
			if bytes.Contains(store.output, []byte("PRIVATE_GPS_COORDINATES")) {
				t.Fatal("private metadata survived encoding")
			}
			if store.target == "tenants/tenant/owners/owner/assets/asset" || !strings.HasPrefix(store.target, "tenants/tenant/owners/owner/assets/asset/visual-v1/") {
				t.Fatal("processed original mutable upload key")
			}
			if !bytes.Equal(store.source, payload) {
				t.Fatal("overwrote original upload")
			}
			digest := sha256.Sum256(store.output)
			if value.SHA256 != hex.EncodeToString(digest[:]) || !strings.HasSuffix(value.ObjectKey, value.SHA256) {
				t.Fatal("receipt did not bind actual bytes")
			}
			decoded, _, err := image.DecodeConfig(bytes.NewReader(store.output))
			if err != nil || decoded.Width != width || decoded.Height != height {
				t.Fatalf("invalid output %v", err)
			}
		})
	}
}
func TestProcessPrivateImageRejectsInvalidOrExcessiveImagesBeforeWriting(t *testing.T) {
	large := image.NewRGBA(image.Rect(0, 0, 4097, 1))
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, large); err != nil {
		t.Fatal(err)
	}
	for _, payload := range [][]byte{nil, []byte("not a photo"), encoded.Bytes(), make([]byte, (5<<20)+1)} {
		store := &imageProcessingStore{source: payload}
		if _, err := ProcessPrivateImage(context.Background(), store, "tenants/tenant/owners/owner/assets/asset", PurposeAvatar); err == nil || store.writes != 0 {
			t.Fatalf("invalid input processed: %d %v", len(payload), err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ProcessPrivateImage(ctx, &imageProcessingStore{source: []byte("photo")}, "tenants/tenant/owners/owner/assets/asset", PurposeAvatar); err == nil {
		t.Fatal("cancelled processing ran")
	}
	if _, err := ProcessPrivateImage(context.Background(), &imageProcessingStore{}, "tenants/tenant/owners/owner/assets/asset", PurposeIdentityDocument); err == nil {
		t.Fatal("identity document sent to avatar image pipeline")
	}
}
