package media

import (
	"context"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type privateReadTestSigner struct {
	fakeSigner
	unsafe bool
}

func (signer privateReadTestSigner) PresentPrivate(_ context.Context, key, _ string, expires time.Time) (string, error) {
	if signer.unsafe {
		return "http://unsafe.example/audio", nil
	}
	return "https://private.example/" + key + "?signed=test", nil
}
func voiceReadFixture(t *testing.T) (*Service, *PrivateReadSigner, PrivateReadClaims, *time.Time) {
	t.Helper()
	service, objects, now := newProcessingFixture(t)
	service.signer = privateReadTestSigner{}
	signer, err := NewPrivateReadSigner([]byte(strings.Repeat("k", 32)), func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	service.SetPrivateReadVerifier(signer)
	body := []byte("actual synthetic audio input fixture")
	request := fixturePrivateRequest(PurposeSocialVoice, "", "audio/mp4", body)
	grant, err := service.Presign(t.Context(), "tenant-synthetic", "IN", "sender-a", request)
	if err != nil {
		t.Fatal(err)
	}
	objects.putFixture(grant.Asset.ObjectKey, request.ContentType, body)
	service.processor = processFunc(func(_ context.Context, key string, purpose Purpose) error {
		if purpose != PurposeSocialVoice {
			t.Fatal("wrong voice processor purpose")
		}
		objects.putFixture(key, "audio/mp4", []byte("processed synthetic audio fixture"))
		return nil
	})
	if _, err = service.Complete(t.Context(), "tenant-synthetic", "sender-a", grant.Asset.ID); err != nil {
		t.Fatal(err)
	}
	asset := processFixtureReady(t, service, "tenant-synthetic", "sender-a", grant.Asset.ID)
	if !sealedPrivateAsset(asset) {
		t.Fatal("worker did not seal voice reference")
	}
	return service, signer, PrivateReadClaims{TenantID: "tenant-synthetic", Country: "IN", RequesterID: "recipient-b", OwnerID: "sender-a", AssetID: grant.Asset.ID, ConversationID: "conversation-001", MessageID: "message-001", ExpiresAt: now.Add(time.Hour).Unix()}, now
}
func TestPrivateVoiceReadRequiresSignedRequesterScopeAndReadyAudio(t *testing.T) {
	service, signer, claims, now := voiceReadFixture(t)
	token, err := signer.Issue(claims)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token)
	if err != nil || resolved.AssetID != claims.AssetID || resolved.ExpiresAt.After(now.Add(time.Minute)) {
		t.Fatalf("voice read: %+v %v", resolved, err)
	}
	for _, scope := range [][3]string{{"other-tenant", "IN", claims.RequesterID}, {claims.TenantID, "NG", claims.RequesterID}, {claims.TenantID, "IN", "sender-a"}} {
		if _, err := service.ResolvePrivatePresentation(t.Context(), scope[0], scope[1], scope[2], token); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cross-scope grant accepted: %v", err)
		}
	}
	if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, "x"+token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forged token: %v", err)
	}
	other := claims
	other.OwnerID = "other-owner"
	otherToken, _ := signer.Issue(other)
	if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, otherToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner substitution accepted: %v", err)
	}
	public, err := service.ResolvePresentations(t.Context(), claims.TenantID, claims.Country, []string{claims.AssetID})
	if err != nil || len(public.Items) != 0 {
		t.Fatalf("private voice became public: %+v %v", public, err)
	}
	*now = now.Add(61 * time.Second)
	if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired grant accepted: %v", err)
	}
}
func TestPrivateVoiceReadRetentionDeletionAndUnsafeSignerFailClosed(t *testing.T) {
	service, signer, claims, now := voiceReadFixture(t)
	claims.ExpiresAt = now.Add(10 * time.Second).Unix()
	token, _ := signer.Issue(claims)
	resolved, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token)
	if err != nil || resolved.ExpiresAt.Unix() != claims.ExpiresAt {
		t.Fatalf("read outlived domain retention: %+v %v", resolved, err)
	}
	service.signer = privateReadTestSigner{unsafe: true}
	if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); !errors.Is(err, ErrDependency) {
		t.Fatalf("unsafe private URL accepted: %v", err)
	}
	service.signer = privateReadTestSigner{}
	if err := service.Delete(t.Context(), claims.TenantID, claims.OwnerID, claims.AssetID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted voice read: %v", err)
	}
}
func TestPrivateReadHTTPBridgeUsesCanonicalActorAndRejectsOwnerInjection(t *testing.T) {
	service, signer, claims, _ := voiceReadFixture(t)
	handler, _ := NewHandler(service)
	server := httptest.NewServer(handler)
	defer server.Close()
	base, _ := url.Parse(server.URL)
	resolver, err := NewHTTPPrivateReadResolver(base, &http.Client{Timeout: time.Second}, signer)
	if err != nil {
		t.Fatal(err)
	}
	result, err := resolver.ResolvePrivateRead(t.Context(), claims)
	if err != nil || result.AssetID != claims.AssetID {
		t.Fatalf("private HTTP read: %+v %v", result, err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/media/private:resolve", strings.NewReader(`{"grant":"opaque","owner_id":"sender-a"}`))
	request.Header.Set("X-Planext4u-Tenant", claims.TenantID)
	request.Header.Set("X-Planext4u-Country", claims.Country)
	request.Header.Set("X-Planext4u-Subject", claims.RequesterID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 422 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("owner injection response: %d %s", response.Code, response.Body.String())
	}
}
func TestPrivateVoiceReadCannotResolveUnreadyOrOtherPurpose(t *testing.T) {
	service, signer, claims, _ := voiceReadFixture(t)
	for _, request := range []PresignRequest{{Purpose: PurposeSocialVoice, ContentType: "audio/mp4", SizeBytes: 10, SHA256: strings.Repeat("a", 64)}, {Purpose: PurposeIdentityDocument, ContentType: "image/png", SizeBytes: 10, SHA256: strings.Repeat("a", 64)}} {
		grant, err := service.Presign(context.Background(), claims.TenantID, claims.Country, claims.OwnerID, request)
		if err != nil {
			t.Fatal(err)
		}
		claims.AssetID = grant.Asset.ID
		token, _ := signer.Issue(claims)
		if _, err := service.ResolvePrivatePresentation(t.Context(), claims.TenantID, claims.Country, claims.RequesterID, token); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unsafe asset accepted: %v", err)
		}
	}
}

func TestPrivateVoiceS3ReadUsesSignedNoStoreAudioURL(t *testing.T) {
	now := time.Now().UTC()
	client := s3.New(s3.Options{Region: "ap-south-1", Credentials: credentials.NewStaticCredentialsProvider("unit-test-access", "unit-test-private-secret", ""), BaseEndpoint: aws.String("https://storage.example"), UsePathStyle: true})
	adapter, err := NewS3Adapter(client, "private-test-bucket", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	signed, err := adapter.PresentPrivate(t.Context(), "tenants/tenant/owners/sender/media/voice-id", "audio/mp4", now.Add(45*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if parsed.Scheme != "https" || query.Get("X-Amz-Signature") == "" || query.Get("X-Amz-Expires") != "45" || query.Get("response-cache-control") != "private, no-store" || query.Get("response-content-type") != "audio/mp4" {
		t.Fatalf("unsafe audio signing parameters: host=%s expires=%s", parsed.Host, query.Get("X-Amz-Expires"))
	}
	if _, err := adapter.PresentPrivate(t.Context(), "tenants/tenant/owners/sender/media/voice-id", "application/pdf", now.Add(time.Minute)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("private voice grant permitted other purpose: %v", err)
	}
}
