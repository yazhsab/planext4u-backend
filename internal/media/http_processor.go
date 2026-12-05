package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// HTTPPrivateProcessor calls an environment-owned processor with private storage
// access. No object URL, credential or raw bytes are returned to the mobile app.
type HTTPPrivateProcessor struct {
	endpoint *url.URL
	client   *http.Client
	token    string
}

func NewHTTPPrivateProcessor(endpoint *url.URL, client *http.Client, token string) (*HTTPPrivateProcessor, error) {
	token = strings.TrimSpace(token)
	if endpoint == nil || !endpoint.IsAbs() || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || client == nil || client.Timeout <= 0 || len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, "\r\n") {
		return nil, ErrInvalidRequest
	}
	copyURL := *endpoint
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPPrivateProcessor{endpoint: &copyURL, client: &copyClient, token: token}, nil
}

func (processor *HTTPPrivateProcessor) Process(ctx context.Context, objectKey string, purpose Purpose) error {
	if !validObjectKey(objectKey) || !requiresProcessing(purpose) {
		return ErrInvalidRequest
	}
	input := map[string]any{"object_key": objectKey, "purpose": string(purpose)}
	if listingImagePurpose(purpose) {
		input["strip_metadata"] = true
		input["reencode_image"] = true
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, processor.endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+processor.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := processor.client.Do(request)
	if err != nil {
		return ErrDependency
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ErrDependency
	}
	var result struct {
		Processed        bool    `json:"processed"`
		Purpose          Purpose `json:"purpose"`
		MetadataStripped bool    `json:"metadata_stripped"`
		DecodedImage     bool    `json:"decoded_image"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF || !result.Processed || result.Purpose != purpose || (listingImagePurpose(purpose) && (!result.MetadataStripped || !result.DecodedImage)) {
		return errors.New("private processor did not attest completion")
	}
	return nil
}
