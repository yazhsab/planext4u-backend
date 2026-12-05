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
	"net/http"
	"net/url"
	"strings"
)

type ProcessedDeliveryPhoto struct {
	Payload     []byte
	ContentType string
}

type DeliveryPhotoProcessor interface {
	ProcessDeliveryPhoto(context.Context, []byte, string) (ProcessedDeliveryPhoto, error)
}

type DeliveryPhotoScanner interface {
	ScanDeliveryPhoto(context.Context, []byte) (ScanResult, error)
}

// HTTPDeliveryPhotoProcessor receives pinned bytes, never a storage key or an
// upload credential. Processing must attest the exact source and blur check.
// The backend decodes and re-encodes its result to remove image metadata.
type HTTPDeliveryPhotoProcessor struct {
	endpoint *url.URL
	client   *http.Client
	token    string
}

func NewHTTPDeliveryPhotoProcessor(endpoint *url.URL, client *http.Client, token string) (*HTTPDeliveryPhotoProcessor, error) {
	token = strings.TrimSpace(token)
	if endpoint == nil || !endpoint.IsAbs() || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || client == nil || client.Timeout <= 0 || len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, "\r\n") {
		return nil, ErrInvalidRequest
	}
	u, c := *endpoint, *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPDeliveryPhotoProcessor{endpoint: &u, client: &c, token: token}, nil
}

func (p *HTTPDeliveryPhotoProcessor) ProcessDeliveryPhoto(ctx context.Context, input []byte, kind string) (ProcessedDeliveryPhoto, error) {
	if ctx == nil || p == nil || !validDeliveryPhotoBytes(input, kind) {
		return ProcessedDeliveryPhoto{}, ErrInvalidRequest
	}
	sum := sha256.Sum256(input)
	source := hex.EncodeToString(sum[:])
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint.String(), bytes.NewReader(input))
	if err != nil {
		return ProcessedDeliveryPhoto{}, ErrDependency
	}
	r.Header.Set("Authorization", "Bearer "+p.token)
	r.Header.Set("Content-Type", kind)
	r.Header.Set("Accept", "image/jpeg, image/png")
	r.Header.Set("X-Planext4u-Photo-Source-Sha256", source)
	r.Header.Set("X-Planext4u-Media-Purpose", string(PurposeDeliveryPhoto))
	response, err := p.client.Do(r)
	if err != nil {
		return ProcessedDeliveryPhoto{}, ErrDependency
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Planext4u-Photo-Source-Sha256") != source || response.Header.Get("X-Planext4u-Photo-Processing-Version") != PrivateProcessingVersion ||
		response.Header.Get("X-Planext4u-Photo-Blur-Checked") != "true" || response.ContentLength > 10<<20 {
		return ProcessedDeliveryPhoto{}, ErrDependency
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, (10<<20)+1))
	if err != nil {
		return ProcessedDeliveryPhoto{}, ErrDependency
	}
	kind = response.Header.Get("Content-Type")
	if !validDeliveryPhotoBytes(payload, kind) {
		return ProcessedDeliveryPhoto{}, ErrInvalidRequest
	}
	return ProcessedDeliveryPhoto{Payload: payload, ContentType: kind}, nil
}

func validDeliveryPhotoBytes(payload []byte, kind string) bool {
	if len(payload) == 0 || len(payload) > 10<<20 || (kind != "image/png" && kind != "image/jpeg") {
		return false
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(payload))
	return err == nil && safeVisualDimensions(config.Width, config.Height) && ((kind == "image/png" && format == "png") || (kind == "image/jpeg" && format == "jpeg"))
}

func sanitizeDeliveryPhoto(ctx context.Context, payload []byte, kind string) (ProcessedDeliveryPhoto, error) {
	if ctx == nil || !validDeliveryPhotoBytes(payload, kind) {
		return ProcessedDeliveryPhoto{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return ProcessedDeliveryPhoto{}, err
	}
	decoded, format, err := image.Decode(bytes.NewReader(payload))
	if err != nil || !safeVisualDimensions(decoded.Bounds().Dx(), decoded.Bounds().Dy()) {
		return ProcessedDeliveryPhoto{}, ErrInvalidRequest
	}
	out := &boundedVisualBuffer{ctx: ctx, limit: 10 << 20}
	if format == "jpeg" {
		err = jpeg.Encode(out, decoded, &jpeg.Options{Quality: 85})
	} else if format == "png" {
		err = png.Encode(out, decoded)
	} else {
		return ProcessedDeliveryPhoto{}, ErrInvalidRequest
	}
	if err != nil {
		return ProcessedDeliveryPhoto{}, err
	}
	return ProcessedDeliveryPhoto{Payload: bytes.Clone(out.Bytes()), ContentType: kind}, nil
}

func (scanner *HTTPMalwareScanner) ScanDeliveryPhoto(ctx context.Context, payload []byte) (ScanResult, error) {
	if ctx == nil || len(payload) == 0 || len(payload) > 10<<20 {
		return ScanResult{}, ErrInvalidRequest
	}
	return scanner.scan(ctx, payload, "application/octet-stream")
}

var _ DeliveryPhotoProcessor = (*HTTPDeliveryPhotoProcessor)(nil)
var _ DeliveryPhotoScanner = (*HTTPMalwareScanner)(nil)

func photoPayloadSHA(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}
