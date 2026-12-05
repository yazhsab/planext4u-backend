package media

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

const photoUploadFixtureKey = "SYNTHETIC_PHOTO_UPLOAD"
const photoProcessFixtureKey = "SYNTHETIC_PHOTO_PROCESS"

type photoUploadWireObject struct {
	version, kind string
	payload       []byte
	metadata      map[string]string
}
type photoUploadWire struct {
	mu                                   sync.Mutex
	base                                 *photoS3Wire
	objects                              map[string]photoUploadWireObject
	created, originalReads, derivedReads int
	loseProcessedReply                   bool
}

func photoImageFixture(t *testing.T, seed uint8) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	for x := 0; x < 24; x++ {
		for y := 0; y < 24; y++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x*7) + seed, G: uint8(y * 11), B: uint8(x * y), A: 255})
		}
	}
	var output bytes.Buffer
	if err := png.Encode(&output, img); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func newPhotoUploadWire(t *testing.T) *photoUploadWire {
	return &photoUploadWire{base: newPhotoS3Wire(t), objects: make(map[string]photoUploadWireObject)}
}

func (w *photoUploadWire) config() aws.Config {
	cfg := w.base.config()
	cfg.HTTPClient = &http.Client{Transport: w}
	return cfg
}

func (w *photoUploadWire) storage(t *testing.T) *S3DeliveryPhotoStorage {
	t.Helper()
	s, err := NewS3DeliveryPhotoStorage(t.Context(), w.config(), w.base.binding, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (w *photoUploadWire) asset(t *testing.T, payload []byte) Asset {
	t.Helper()
	a := w.base.asset
	a.State = StatePendingUpload
	a.Version = 1
	a.ReadyAt = nil
	a.ProcessedAt = nil
	a.PrivateProcessingVersion = ""
	a.ProcessingSourceSHA256 = ""
	a.ContentType = "image/png"
	a.SizeBytes = int64(len(payload))
	a.SHA256 = photoPayloadSHA(payload)
	a.ObjectKey = objectKey(a.TenantID, a.OwnerID, a.ID)
	a.CreatedAt = time.Now().UTC()
	a.UploadExpiresAt = a.CreatedAt.Add(5 * time.Minute)
	return a
}

func (w *photoUploadWire) upload(t *testing.T, location string, headers map[string]string, payload []byte) {
	t.Helper()
	r, err := http.NewRequest(http.MethodPut, location, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	response, err := w.RoundTrip(r)
	if err != nil || response.StatusCode != 200 {
		t.Fatal("synthetic create-only upload failed", err)
	}
	response.Body.Close()
}

func (w *photoUploadWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.base.t
	t.Helper()
	b := w.base.binding
	if r.URL.Host == "sts."+b.Region+".amazonaws.com" {
		return w.sts(r)
	}
	if r.URL.Scheme != "https" {
		t.Fatal("photo provider used non-TLS transport")
	}
	bucket := strings.TrimSuffix(r.URL.Host, ".s3."+b.Region+".amazonaws.com")
	if bucket != b.OriginalBucket && bucket != b.ProcessedBucket {
		t.Fatal("photo escaped dedicated storage")
	}
	credential := ""
	token := r.Header.Get("X-Amz-Security-Token")
	if parts := strings.SplitN(r.Header.Get("Authorization"), "Credential=", 2); len(parts) == 2 {
		credential = strings.SplitN(parts[1], "/", 2)[0]
	}
	presigned := r.URL.Query().Get("X-Amz-Algorithm") != ""
	if presigned {
		credential = strings.SplitN(r.URL.Query().Get("X-Amz-Credential"), "/", 2)[0]
		token = r.URL.Query().Get("X-Amz-Security-Token")
	}
	if credential != photoUploadFixtureKey && credential != photoProcessFixtureKey || token != "synthetic-"+credential {
		t.Fatal("photo request used bootstrap or wrong role credentials")
	}
	if !presigned && (r.Header.Get("X-Amz-Expected-Bucket-Owner") != b.AccountID || !strings.Contains(r.Header.Get("Authorization"), "x-amz-expected-bucket-owner")) {
		t.Fatal("missing signed bucket owner")
	}
	if r.URL.Path == "/" {
		if r.URL.Query().Has("versions") {
			prefix := r.URL.Query().Get("prefix")
			keys := make([]string, 0)
			for identity := range w.objects {
				if strings.HasPrefix(identity, bucket+"/"+prefix) {
					keys = append(keys, identity)
				}
			}
			sort.Strings(keys)
			var out strings.Builder
			out.WriteString("<ListVersionsResult><IsTruncated>false</IsTruncated>")
			for _, identity := range keys {
				object := w.objects[identity]
				out.WriteString("<Version><Key>")
				_ = xml.EscapeText(&out, []byte(strings.TrimPrefix(identity, bucket+"/")))
				out.WriteString("</Key><VersionId>")
				_ = xml.EscapeText(&out, []byte(object.version))
				fmt.Fprintf(&out, "</VersionId><LastModified>%s</LastModified></Version>", w.base.now.Format(time.RFC3339))
			}
			out.WriteString("</ListVersionsResult>")
			return signaturePurgeReply(r, 200, out.String()), nil
		}
		copy := r.Clone(r.Context())
		copy.Header = r.Header.Clone()
		copy.Header.Set("Authorization", "Credential="+syntheticSignatureWorkerKey+"/ signedheaders=x-amz-expected-bucket-owner")
		copy.Header.Set("X-Amz-Security-Token", "synthetic-assumed-session")
		return w.base.RoundTrip(copy)
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if !strings.HasPrefix(key, b.KeyPrefix) || !validObjectKey(key) {
		t.Fatal("photo object escaped owner prefix")
	}
	objectID := bucket + "/" + key
	if bucket == b.OriginalBucket && credential != photoUploadFixtureKey || bucket == b.ProcessedBucket && credential != photoProcessFixtureKey {
		t.Fatal("wrong role read or wrote photo bytes")
	}
	switch r.Method {
	case http.MethodPut:
		if r.Header.Get("If-None-Match") != "*" || r.Header.Get("If-Match") != "" || r.URL.Query().Has("versionId") {
			t.Fatal("photo publication was not create-only")
		}
		if bucket == b.OriginalBucket && (!presigned || r.URL.Query().Get("x-amz-expected-bucket-owner") != b.AccountID) {
			t.Fatal("original upload did not use exact owner-signed grant")
		}
		if _, exists := w.objects[objectID]; exists {
			return signaturePurgeError(r, 412, "PreconditionFailed"), nil
		}
		payload, err := io.ReadAll(io.LimitReader(r.Body, (10<<20)+1))
		if err != nil || len(payload) == 0 || len(payload) > 10<<20 || r.ContentLength != int64(len(payload)) {
			t.Fatal("invalid provider payload")
		}
		checksum := photoPayloadSHA(payload)
		raw, _ := hex.DecodeString(checksum)
		if r.Header.Get("X-Amz-Checksum-Sha256") != base64.StdEncoding.EncodeToString(raw) || r.Header.Get("X-Amz-Meta-Sha256") != checksum {
			t.Fatal("photo write lacked exact provider checksum")
		}
		metadata := map[string]string{"sha256": checksum}
		if bucket == b.ProcessedBucket {
			metadata[photoSourceMetadata] = r.Header.Get("X-Amz-Meta-" + photoSourceMetadata)
			metadata[photoProcessingMetadata] = r.Header.Get("X-Amz-Meta-" + photoProcessingMetadata)
			if metadata[photoProcessingMetadata] != PrivateProcessingVersion || !strings.HasSuffix(key, "/"+PrivateProcessingVersion+"/"+metadata[photoSourceMetadata]) {
				t.Fatal("derived write lost source binding")
			}
		}
		w.created++
		version := fmt.Sprintf("synthetic-photo-version-%d", w.created)
		w.objects[objectID] = photoUploadWireObject{version: version, kind: r.Header.Get("Content-Type"), payload: bytes.Clone(payload), metadata: metadata}
		if bucket == b.ProcessedBucket && w.loseProcessedReply {
			w.loseProcessedReply = false
			return nil, errors.New("synthetic lost derived PUT response")
		}
		response := signaturePurgeReply(r, 200, "")
		response.Header.Set("X-Amz-Version-Id", version)
		return response, nil
	case http.MethodHead, http.MethodGet:
		object, exists := w.objects[objectID]
		if !exists {
			return signaturePurgeError(r, 404, "NoSuchKey"), nil
		}
		version := r.URL.Query().Get("versionId")
		if version != "" && version != object.version {
			return signaturePurgeError(r, 404, "NoSuchVersion"), nil
		}
		if r.Method == http.MethodGet && version == "" {
			t.Fatal("photo processing read an unpinned current object")
		}
		if r.Method == http.MethodGet && r.Header.Get("X-Amz-Checksum-Mode") != "ENABLED" {
			t.Fatal("photo read omitted full-object checksum")
		}
		response := signaturePurgeReply(r, 200, "")
		response.Header.Set("Content-Type", object.kind)
		response.Header.Set("Content-Length", strconv.Itoa(len(object.payload)))
		response.Header.Set("X-Amz-Version-Id", object.version)
		response.Header.Set("X-Amz-Checksum-Type", "FULL_OBJECT")
		sha, _ := hex.DecodeString(photoPayloadSHA(object.payload))
		response.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sha))
		for key, value := range object.metadata {
			response.Header.Set("X-Amz-Meta-"+key, value)
		}
		if r.Method == http.MethodGet {
			response.Body = io.NopCloser(bytes.NewReader(bytes.Clone(object.payload)))
			if bucket == b.OriginalBucket {
				w.originalReads++
			} else {
				w.derivedReads++
			}
		}
		return response, nil
	default:
		t.Fatal("photo upload/processing path attempted deletion or unsupported operation")
		return nil, nil
	}
}

func (w *photoUploadWire) sts(r *http.Request) (*http.Response, error) {
	t := w.base.t
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	b := w.base.binding
	role, session, key := "", "", ""
	if values.Get("Action") == "AssumeRole" {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential="+syntheticSignatureBaseKey+"/") {
			t.Fatal("role assumption did not use bootstrap")
		}
		switch values.Get("RoleArn") {
		case b.UploadRoleARN:
			role, session, key = b.UploadRoleARN, photoUploadRoleSession, photoUploadFixtureKey
		case b.ProcessorRoleARN:
			role, session, key = b.ProcessorRoleARN, photoProcessRoleSession, photoProcessFixtureKey
		default:
			t.Fatal("unapproved photo role")
		}
		if values.Get("RoleSessionName") != session {
			t.Fatal("incorrect photo role session")
		}
	} else {
		if values.Get("Action") != "GetCallerIdentity" {
			t.Fatal("unexpected STS action")
		}
		if strings.Contains(r.Header.Get("Authorization"), "Credential="+photoUploadFixtureKey+"/") {
			role, session, key = b.UploadRoleARN, photoUploadRoleSession, photoUploadFixtureKey
		} else if strings.Contains(r.Header.Get("Authorization"), "Credential="+photoProcessFixtureKey+"/") {
			role, session, key = b.ProcessorRoleARN, photoProcessRoleSession, photoProcessFixtureKey
		} else {
			t.Fatal("identity check omitted assumed photo credentials")
		}
	}
	arn := "arn:aws:sts::" + b.AccountID + ":assumed-role/" + role[strings.LastIndex(role, "/")+1:] + "/" + session
	if values.Get("Action") == "GetCallerIdentity" {
		return signaturePurgeReply(r, 200, "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>"+b.AccountID+"</Account><Arn>"+arn+"</Arn><UserId>synthetic-role</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>"), nil
	}
	return signaturePurgeReply(r, 200, "<AssumeRoleResponse><AssumeRoleResult><AssumedRoleUser><Arn>"+arn+"</Arn><AssumedRoleId>synthetic-role</AssumedRoleId></AssumedRoleUser><Credentials><AccessKeyId>"+key+"</AccessKeyId><SecretAccessKey>synthetic-secret</SecretAccessKey><SessionToken>synthetic-"+key+"</SessionToken><Expiration>"+time.Now().UTC().Add(time.Hour).Format(time.RFC3339)+"</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"), nil
}

func TestS3DeliveryPhotoUploadPinsBothImmutableVersions(t *testing.T) {
	w := newPhotoUploadWire(t)
	s := w.storage(t)
	input, output := photoImageFixture(t, 1), photoImageFixture(t, 2)
	a := w.asset(t, input)
	location, headers, err := s.PresignPhoto(t.Context(), a)
	if err != nil || headers["if-none-match"] != "*" {
		t.Fatal("create-only original grant failed", err)
	}
	w.upload(t, location, headers, input)
	original, err := s.InspectPhotoOriginal(t.Context(), a)
	if err != nil || !validSignatureOriginalVersionID(original.VersionID) {
		t.Fatal(err)
	}
	if got, err := s.ReadPhotoOriginal(t.Context(), a, original); err != nil || !bytes.Equal(got, input) {
		t.Fatal("original was not read by exact version", err)
	}
	w.loseProcessedReply = true
	derived, err := s.PublishPhotoProcessed(t.Context(), a, "image/png", output)
	if err != nil || derived.VersionID == original.VersionID || derived.Metadata.SHA256 != photoPayloadSHA(output) {
		t.Fatal("lost publication response did not recover exact derived version", err)
	}
	if got, err := s.ReadPhotoProcessed(t.Context(), a, derived); err != nil || !bytes.Equal(got, output) {
		t.Fatal("derived bytes not pinned", err)
	}
	if retry, err := s.PublishPhotoProcessed(t.Context(), a, "image/png", output); err != nil || retry != derived || w.created != 2 {
		t.Fatal("retry overwrote a photo object", err)
	}
	if _, err := s.PublishPhotoProcessed(t.Context(), a, "image/png", photoImageFixture(t, 3)); err == nil || w.created != 2 {
		t.Fatal("changed processing output replaced immutable object")
	}
	if len(w.objects) != 2 || w.originalReads != 1 || w.derivedReads != 1 {
		t.Fatal("original retention or role-scoped reads failed")
	}
}

func TestS3DeliveryPhotoUploadRejectsWrongScopeAndProvenance(t *testing.T) {
	for _, name := range []string{"foreign-country", "foreign-tenant", "bad-task", "expired", "original-checksum", "processed-source", "processed-version"} {
		t.Run(name, func(t *testing.T) {
			w := newPhotoUploadWire(t)
			s := w.storage(t)
			input := photoImageFixture(t, 4)
			a := w.asset(t, input)
			if name == "foreign-country" {
				a.Country = "NG"
			} else if name == "foreign-tenant" {
				a.TenantID = w.base.pending.Pending.Anchor.PhotoBundle.CustomerID
			} else if name == "bad-task" {
				a.ResourceID = "unbound-task"
			} else if name == "expired" {
				a.UploadExpiresAt = time.Now().Add(-time.Second)
			}
			location, headers, err := s.PresignPhoto(t.Context(), a)
			if name == "foreign-country" || name == "foreign-tenant" || name == "bad-task" || name == "expired" {
				if err == nil || location != "" {
					t.Fatal("invalid original grant accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			w.upload(t, location, headers, input)
			original, err := s.InspectPhotoOriginal(t.Context(), a)
			if err != nil {
				t.Fatal(err)
			}
			if name == "original-checksum" {
				key := w.base.binding.OriginalBucket + "/" + a.ObjectKey
				object := w.objects[key]
				object.payload = photoImageFixture(t, 5)
				w.objects[key] = object
				if _, err := s.ReadPhotoOriginal(t.Context(), a, original); err == nil {
					t.Fatal("altered original bytes reached processor")
				}
				return
			}
			if _, err := s.PublishPhotoProcessed(t.Context(), a, "image/png", input); err != nil {
				t.Fatal(err)
			}
			key := w.base.binding.ProcessedBucket + "/" + a.ObjectKey + "/" + PrivateProcessingVersion + "/" + a.SHA256
			object := w.objects[key]
			if name == "processed-source" {
				object.metadata[photoSourceMetadata] = strings.Repeat("f", 64)
			} else {
				object.metadata[photoProcessingMetadata] = "unapproved-v2"
			}
			w.objects[key] = object
			if _, _, err := s.InspectPhotoProcessed(t.Context(), a); err == nil {
				t.Fatal("unbound processing metadata accepted")
			}
		})
	}
}
