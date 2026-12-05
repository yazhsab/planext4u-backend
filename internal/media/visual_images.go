package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/jpeg"
	"image/png"
	"io"

	_ "golang.org/x/image/webp"
)

// ProcessingObjectStore never exposes object locations to a caller. Processed
// bytes are conditionally created at a separate immutable content-addressed key.
type ProcessingObjectStore interface {
	ReadForProcessing(context.Context, string, int64) ([]byte, error)
	ReplaceProcessed(context.Context, string, string, []byte) error
}
type ProcessedVisual struct {
	ObjectKey     string
	ContentType   string
	Width, Height int
	SizeBytes     int64
	SHA256        string
	DurationMS    int64
}

func ProcessPrivateImage(ctx context.Context, store ProcessingObjectStore, key string, purpose Purpose) (ProcessedVisual, error) {
	if ctx == nil || store == nil || !validObjectKey(key) || (purpose != PurposeAvatar && purpose != PurposeSocialImage && !listingImagePurpose(purpose)) {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	limit := int64(15 << 20)
	if purpose == PurposeAvatar {
		limit = 5 << 20
	}
	payload, err := store.ReadForProcessing(ctx, key, limit)
	if err != nil {
		return ProcessedVisual{}, err
	}
	if len(payload) == 0 || int64(len(payload)) > limit {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	if err = ctx.Err(); err != nil {
		return ProcessedVisual{}, err
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(payload))
	if err != nil || (format != "jpeg" && format != "png" && format != "webp") || !safeVisualDimensions(config.Width, config.Height) {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	decoded, actualFormat, err := image.Decode(bytes.NewReader(payload))
	if err != nil || actualFormat != format || decoded.Bounds().Dx() != config.Width || decoded.Bounds().Dy() != config.Height {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	if err = ctx.Err(); err != nil {
		return ProcessedVisual{}, err
	}
	output := &boundedVisualBuffer{ctx: ctx, limit: limit}
	contentType := "image/png"
	if format == "jpeg" {
		contentType = "image/jpeg"
		err = jpeg.Encode(output, decoded, &jpeg.Options{Quality: 85})
	} else {
		encoder := png.Encoder{CompressionLevel: png.DefaultCompression}
		err = encoder.Encode(output, decoded)
	}
	if err != nil {
		return ProcessedVisual{}, err
	}
	if output.Len() == 0 {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	digest := sha256.Sum256(output.Bytes())
	checksum := hex.EncodeToString(digest[:])
	target := key + "/" + VisualProcessingVersion + "/" + checksum
	if !validObjectKey(target) {
		return ProcessedVisual{}, ErrInvalidRequest
	}
	if err = store.ReplaceProcessed(ctx, target, contentType, output.Bytes()); err != nil {
		return ProcessedVisual{}, err
	}
	return ProcessedVisual{ObjectKey: target, ContentType: contentType, Width: config.Width, Height: config.Height, SizeBytes: int64(output.Len()), SHA256: checksum}, nil
}
func safeVisualDimensions(width, height int) bool {
	return width > 0 && height > 0 && width <= 4096 && height <= 4096 && int64(width)*int64(height) <= 20000000
}

type boundedVisualBuffer struct {
	bytes.Buffer
	ctx   context.Context
	limit int64
}

func (buffer *boundedVisualBuffer) Write(value []byte) (int, error) {
	if err := buffer.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(value)) > buffer.limit-int64(buffer.Len()) {
		return 0, ErrInvalidRequest
	}
	return buffer.Buffer.Write(value)
}

var _ io.Writer = (*boundedVisualBuffer)(nil)
