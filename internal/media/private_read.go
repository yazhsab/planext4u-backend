package media

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PrivateReadClaims are issued only after the social authority has checked the
// current message participant, block/privacy controls, media state and retention.
// They are never accepted as client-authored owner substitution.
type PrivateReadClaims struct {
	TenantID       string  `json:"tenant_id"`
	Country        string  `json:"country"`
	RequesterID    string  `json:"requester_id"`
	OwnerID        string  `json:"owner_id"`
	AssetID        string  `json:"asset_id"`
	Purpose        Purpose `json:"purpose"`
	ConversationID string  `json:"conversation_id,omitempty"`
	MessageID      string  `json:"message_id,omitempty"`
	ListingID      string  `json:"listing_id,omitempty"`
	PostID         string  `json:"post_id,omitempty"`
	EphemeralID    string  `json:"ephemeral_id,omitempty"`
	ProfileID      string  `json:"profile_id,omitempty"`
	ExpiresAt      int64   `json:"expires_at"`
	Audience       string  `json:"audience"`
}
type PrivateReadSigner struct {
	key   []byte
	clock func() time.Time
}

func NewPrivateReadSigner(key []byte, clock func() time.Time) (*PrivateReadSigner, error) {
	if len(key) < 32 || len(key) > 4096 || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &PrivateReadSigner{key: append([]byte{}, key...), clock: clock}, nil
}
func (signer *PrivateReadSigner) Issue(claims PrivateReadClaims) (string, error) {
	if claims.Purpose == "" {
		claims.Purpose = PurposeSocialVoice
	}
	switch claims.Purpose {
	case PurposeSocialVoice:
		claims.Audience = "social-voice-read"
	case PurposeAvatar:
		claims.Audience = "SOCIAL_AVATAR"
	case PurposeSocialImage, PurposeSocialVideo:
		if claims.PostID != "" {
			claims.Audience = "SOCIAL_POST"
		} else {
			claims.Audience = "EPHEMERAL"
		}
	default:
		claims.Audience = "marketplace-image-read"
	}
	expiry := signer.clock().UTC().Add(time.Minute).Unix()
	if claims.ExpiresAt == 0 || claims.ExpiresAt > expiry {
		claims.ExpiresAt = expiry
	}
	if !validPrivateClaims(claims) {
		return "", ErrInvalidRequest
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", ErrInvalidRequest
	}
	payload := base64.RawURLEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, signer.key)
	_, _ = mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}
func (signer *PrivateReadSigner) verify(token, tenant, country, requester string) (PrivateReadClaims, error) {
	if len(token) > 4096 {
		return PrivateReadClaims{}, ErrNotFound
	}
	pieces := strings.Split(token, ".")
	if len(pieces) != 2 {
		return PrivateReadClaims{}, ErrNotFound
	}
	provided, err := base64.RawURLEncoding.DecodeString(pieces[1])
	if err != nil {
		return PrivateReadClaims{}, ErrNotFound
	}
	mac := hmac.New(sha256.New, signer.key)
	_, _ = mac.Write([]byte(pieces[0]))
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return PrivateReadClaims{}, ErrNotFound
	}
	body, err := base64.RawURLEncoding.DecodeString(pieces[0])
	if err != nil {
		return PrivateReadClaims{}, ErrNotFound
	}
	var claims PrivateReadClaims
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&claims) != nil || decoder.Decode(&struct{}{}) != io.EOF || !validPrivateClaims(claims) || claims.TenantID != tenant || claims.Country != country || claims.RequesterID != requester {
		return PrivateReadClaims{}, ErrNotFound
	}
	remaining := time.Unix(claims.ExpiresAt, 0).Sub(signer.clock().UTC())
	if remaining < time.Second || remaining > time.Minute {
		return PrivateReadClaims{}, ErrNotFound
	}
	return claims, nil
}
func validPrivateClaims(claims PrivateReadClaims) bool {
	if !safeID(claims.TenantID) || !validCountry(claims.Country) || !safeID(claims.RequesterID) || !safeID(claims.OwnerID) || !safeID(claims.AssetID) {
		return false
	}
	visualResource := claims.PostID != "" || claims.EphemeralID != "" || claims.ProfileID != ""
	if claims.Purpose == PurposeSocialVoice {
		return !visualResource && claims.Audience == "social-voice-read" && safeID(claims.ConversationID) && safeID(claims.MessageID) && claims.ListingID == ""
	}
	if claims.Purpose == PurposeAvatar {
		return claims.Audience == "SOCIAL_AVATAR" && claims.ProfileID == claims.OwnerID && safeID(claims.ProfileID) && claims.PostID == "" && claims.EphemeralID == "" && claims.ListingID == "" && claims.MessageID == "" && claims.ConversationID == ""
	}
	if claims.Purpose == PurposeSocialImage || claims.Purpose == PurposeSocialVideo {
		return claims.ProfileID == "" && claims.ListingID == "" && claims.MessageID == "" && claims.ConversationID == "" && ((claims.Audience == "SOCIAL_POST" && safeID(claims.PostID) && claims.EphemeralID == "") || (claims.Audience == "EPHEMERAL" && safeID(claims.EphemeralID) && claims.PostID == ""))
	}
	return !visualResource && (claims.Purpose == PurposeHomeListing || claims.Purpose == PurposeClassifiedImage) && claims.Audience == "marketplace-image-read" && safeID(claims.ListingID) && claims.ConversationID == "" && claims.MessageID == ""
}

type PrivatePresentation struct {
	Width       int       `json:"width,omitempty"`
	Height      int       `json:"height,omitempty"`
	DurationMS  int64     `json:"duration_ms,omitempty"`
	AssetID     string    `json:"asset_id"`
	URL         string    `json:"url"`
	ContentType string    `json:"content_type"`
	ExpiresAt   time.Time `json:"expires_at"`
}
type PrivatePresentationSigner interface {
	PresentPrivate(context.Context, string, string, time.Time) (string, error)
}

func (service *Service) SetPrivateReadVerifier(verifier *PrivateReadSigner) {
	service.privateReadVerifier = verifier
}
func (service *Service) ResolvePrivatePresentation(ctx context.Context, tenant, country, requester, grant string) (PrivatePresentation, error) {
	if service.privateReadVerifier == nil {
		return PrivatePresentation{}, ErrDependency
	}
	claims, err := service.privateReadVerifier.verify(grant, tenant, country, requester)
	if err != nil {
		return PrivatePresentation{}, ErrNotFound
	}
	asset, err := service.repository.Get(ctx, tenant, claims.OwnerID, claims.AssetID)
	if errors.Is(err, ErrNotFound) {
		return PrivatePresentation{}, ErrNotFound
	}
	if err != nil {
		return PrivatePresentation{}, ErrDependency
	}
	if asset.Country != country || asset.Purpose != claims.Purpose || asset.State != StateReady || asset.ReadyAt == nil || (listingImagePurpose(asset.Purpose) && asset.ProcessedAt == nil) || (visualPurpose(asset.Purpose) && !sealedVisualAsset(asset)) || (externalProcessingPurpose(asset.Purpose) && !sealedPrivateAsset(asset)) || !validMetadata(ObjectMetadata{ContentType: asset.ContentType, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256}, claims.Purpose) {
		return PrivatePresentation{}, ErrNotFound
	}
	signer, supported := service.signer.(PrivatePresentationSigner)
	if !supported {
		return PrivatePresentation{}, ErrDependency
	}
	expires := time.Unix(claims.ExpiresAt, 0).UTC()
	location, err := signer.PresentPrivate(ctx, asset.ObjectKey, asset.ContentType, expires)
	parsed, parseErr := url.Parse(location)
	if err != nil || parseErr != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return PrivatePresentation{}, ErrDependency
	}
	return PrivatePresentation{AssetID: asset.ID, URL: location, ContentType: asset.ContentType, ExpiresAt: expires, Width: asset.Width, Height: asset.Height, DurationMS: asset.DurationMS}, nil
}
func (handler *Handler) resolvePrivatePresentation(writer http.ResponseWriter, request *http.Request) {
	tenant, country, requester, ok := scope(writer, request)
	if !ok {
		return
	}
	defer request.Body.Close()
	var input struct {
		Grant string `json:"grant"`
	}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		handleError(writer, request, ErrInvalidRequest)
		return
	}
	result, err := handler.service.ResolvePrivatePresentation(request.Context(), tenant, country, requester, input.Grant)
	if err != nil {
		handleError(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}
