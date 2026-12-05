//go:build integration && (linux || darwin)

// Package photorecoveryfixture provides an isolated, persistent SDK wire fixture.
// It is excluded from production builds and never opens a network connection.
package photorecoveryfixture

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const baseKey = "SYNTHETIC_PHOTO_COMMAND_BOOTSTRAP"
const barrierType = "application/vnd.planext4u.private-write-barrier"
const barrierHeader = "X-Amz-Meta-P4u-Private-Write-Barrier"

type Object struct {
	Kind, Key, Version, ContentType, SHA256 string
	SizeBytes                               int64
	LastModified, BarrierAt                 time.Time
	Payload, Barrier                        bool
	Seal                                    string
	History                                 []media.ObjectVersionEntry
	HeldVersion                             string
}

// State retains only synthetic fixture metadata between separate commands.
type State struct {
	Config                  media.S3PhotoBundleRecoveryConfig
	Reader                  string
	Objects                 []Object
	Puts, Deletes, Requests int
	TerminalErasure         bool
	LoseReply, LostReply    string
	LastError               string
}

func Save(path string, state State) error {
	body, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".next", body, 0600); err != nil {
		return err
	}
	return os.Rename(path+".next", path)
}

func Load(path string) (State, error) {
	var state State
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 32<<10 {
		return state, errors.New("private synthetic SDK state unavailable")
	}
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &state) != nil || len(state.Objects) != 2 {
		return state, errors.New("invalid synthetic SDK state")
	}
	return state, nil
}

type statement struct {
	Effect    string                       `json:"Effect"`
	Action    string                       `json:"Action"`
	Resource  string                       `json:"Resource"`
	Condition map[string]map[string]string `json:"Condition"`
}
type session struct {
	phase, arn string
	statement  statement
}
type wire struct {
	path     string
	state    State
	policies map[string][]byte
	issued   map[string]session
}

func Config(ctx context.Context, path string, binding media.DeliveryPhotoStorageBinding) (aws.Config, error) {
	state, err := Load(path)
	if err != nil || state.Config.Binding != binding || ctx.Err() != nil {
		return aws.Config{}, errors.New("synthetic SDK binding changed")
	}
	policies, err := media.DeliveryPhotoRecoveryBucketPolicies(state.Config)
	if err != nil {
		return aws.Config{}, err
	}
	w := &wire{path: path, state: state, policies: policies, issued: make(map[string]session)}
	return aws.Config{Region: binding.Region, Credentials: credentials.NewStaticCredentialsProvider(baseKey, "synthetic-only", ""), HTTPClient: &http.Client{Transport: w}}, nil
}

func reply(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
}
func unavailable(r *http.Request, code string) *http.Response {
	return reply(r, 404, "<Error><Code>"+code+"</Code></Error>")
}

func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := w.roundTrip(r)
	if err != nil {
		w.state.LastError = err.Error()
		_ = Save(w.path, w.state)
		return nil, err
	}
	return response, nil
}

func (w *wire) roundTrip(r *http.Request) (*http.Response, error) {
	if r.Context().Err() != nil || r.URL.Scheme != "https" {
		return nil, errors.New("synthetic SDK request context or scheme invalid")
	}
	if r.URL.Host == "sts."+w.state.Config.Binding.Region+".amazonaws.com" {
		return w.sts(r)
	}
	var issued session
	found := false
	for key, value := range w.issued {
		if strings.Contains(r.Header.Get("Authorization"), "Credential="+key+"/") {
			issued, found = value, true
		}
	}
	binding := w.state.Config.Binding
	if !found || r.Header.Get("X-Amz-Expected-Bucket-Owner") != binding.AccountID || r.Header.Get("X-Amz-Security-Token") != "synthetic-photo-session" ||
		!strings.Contains(r.Header.Get("Authorization"), "x-amz-expected-bucket-owner") {
		return nil, errors.New("unbound synthetic SDK principal or owner")
	}
	bucket := strings.TrimSuffix(r.URL.Host, ".s3."+binding.Region+".amazonaws.com")
	index := -1
	for i, object := range w.state.Objects {
		if object.Kind == "ORIGINAL" && bucket == binding.OriginalBucket || object.Kind == "PROCESSED" && bucket == binding.ProcessedBucket {
			index = i
		}
	}
	if index < 0 {
		return nil, errors.New("synthetic SDK escaped dedicated buckets")
	}
	object := &w.state.Objects[index]
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		conditions := issued.statement.Condition["StringEquals"]
		resource := "arn:" + binding.Partition + ":s3:::" + bucket + r.URL.Path
		if issued.statement.Effect != "Allow" || issued.statement.Resource != resource || len(issued.statement.Condition) != 1 || len(conditions) != 1 || r.URL.Path != "/"+object.Key {
			return nil, errors.New("synthetic mutation escaped exact scoped session")
		}
		if r.Method == http.MethodPut && (issued.phase != "PUT" || issued.statement.Action != "s3:PutObject" || conditions["s3:if-match"] != r.Header.Get("If-Match") || !strings.Contains(r.Header.Get("Authorization"), "if-match")) {
			return nil, errors.New("synthetic conditional PUT session invalid")
		}
		version := r.URL.Query().Get("versionId")
		if r.Method == http.MethodDelete && (issued.phase != "DELETE" || issued.statement.Action != "s3:DeleteObjectVersion" || version == "" || conditions["s3:VersionId"] != version) {
			return nil, errors.New("synthetic version DELETE session invalid")
		}
	} else if issued.phase != "READ" || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil, errors.New("synthetic mutation session attempted reading")
	}
	w.state.Requests++
	response, err := w.s3(r, object)
	if err == nil {
		err = Save(w.path, w.state)
	}
	if err == nil && w.state.LoseReply == r.Method+":"+object.Kind {
		w.state.LostReply, w.state.LoseReply = w.state.LoseReply, ""
		err = Save(w.path, w.state)
		if err == nil {
			err = errors.New("synthetic lost mutation acknowledgement")
		}
	}
	return response, err
}

func (w *wire) sts(r *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	v, parseErr := url.ParseQuery(string(raw))
	if err != nil || parseErr != nil || r.Method != http.MethodPost {
		return nil, errors.New("synthetic regional STS request invalid")
	}
	switch v.Get("Action") {
	case "AssumeRole":
		if !strings.Contains(r.Header.Get("Authorization"), "Credential="+baseKey+"/") {
			return nil, errors.New("synthetic role chained from another session")
		}
		role, name := v.Get("RoleArn"), v.Get("RoleSessionName")
		issued := session{phase: "READ"}
		switch name {
		case "planext4u-photo-recovery-read", "planext4u-delivery-photo-restore":
			if role != w.state.Reader || v.Get("Policy") != "" {
				return nil, errors.New("synthetic read role acquired mutation authority")
			}
		case "planext4u-photo-recovery-put", "planext4u-photo-recovery-delete":
			var policy struct {
				Version   string
				Statement []statement
			}
			if role != w.state.Config.RecoveryRoleARN || v.Get("DurationSeconds") != "900" || json.Unmarshal([]byte(v.Get("Policy")), &policy) != nil || policy.Version != "2012-10-17" || len(policy.Statement) != 1 {
				return nil, errors.New("synthetic mutation policy widened")
			}
			issued.phase, issued.statement = strings.ToUpper(name[strings.LastIndex(name, "-")+1:]), policy.Statement[0]
		default:
			return nil, errors.New("unexpected synthetic role session")
		}
		issued.arn = "arn:" + w.state.Config.Binding.Partition + ":sts::" + w.state.Config.Binding.AccountID + ":assumed-role/" + role[strings.LastIndex(role, "/")+1:] + "/" + name
		key := fmt.Sprintf("SYNTHETIC_PHOTO_COMMAND_%d", len(w.issued)+1)
		w.issued[key] = issued
		return reply(r, 200, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>"+key+"</AccessKeyId><SecretAccessKey>synthetic-only</SecretAccessKey><SessionToken>synthetic-photo-session</SessionToken><Expiration>"+time.Now().UTC().Add(15*time.Minute).Format(time.RFC3339)+"</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"), nil
	case "GetCallerIdentity":
		for key, issued := range w.issued {
			if strings.Contains(r.Header.Get("Authorization"), "Credential="+key+"/") {
				return reply(r, 200, "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>"+w.state.Config.Binding.AccountID+"</Account><Arn>"+issued.arn+"</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>"), nil
			}
		}
	}
	return nil, errors.New("unissued synthetic STS caller")
}

func (w *wire) s3(r *http.Request, object *Object) (*http.Response, error) {
	q := r.URL.Query()
	if q.Has("versions") {
		root := strings.TrimSuffix(w.state.Objects[0].Key, "/")
		if r.Method != http.MethodGet || r.URL.Path != "/" || q.Get("prefix") != object.Key && q.Get("prefix") != root {
			return nil, errors.New("synthetic inventory escaped exact root")
		}
		var out strings.Builder
		out.WriteString("<ListVersionsResult><IsTruncated>false</IsTruncated>")
		var current string
		switch {
		case object.Barrier:
			current = strings.ToLower(object.Kind) + "-barrier"
		case object.Payload:
			current = object.Version
		default:
			var newest time.Time
			for _, item := range object.History {
				if item.LastModified.After(newest) {
					current, newest = item.VersionID, item.LastModified
				}
			}
		}
		row := func(id string, at time.Time, marker bool) {
			element := "Version"
			if marker {
				element = "DeleteMarker"
			}
			out.WriteString("<" + element + "><Key>")
			_ = xml.EscapeText(&out, []byte(object.Key))
			out.WriteString("</Key><VersionId>")
			_ = xml.EscapeText(&out, []byte(id))
			out.WriteString("</VersionId><IsLatest>" + strconv.FormatBool(id == current) + "</IsLatest><LastModified>" + at.UTC().Format(time.RFC3339Nano) + "</LastModified></" + element + ">")
		}
		if object.Barrier {
			row(strings.ToLower(object.Kind)+"-barrier", object.BarrierAt, false)
		}
		if object.Payload {
			row(object.Version, object.LastModified, false)
		}
		for _, item := range object.History {
			row(item.VersionID, item.LastModified, item.DeleteMarker)
		}
		out.WriteString("</ListVersionsResult>")
		return reply(r, 200, out.String()), nil
	}
	if r.URL.Path == "/" {
		if r.Method == http.MethodHead {
			res := reply(r, 200, "")
			res.Header.Set("X-Amz-Bucket-Region", w.state.Config.Binding.Region)
			return res, nil
		}
		if r.Method != http.MethodGet {
			return nil, errors.New("synthetic bucket mutation refused")
		}
		switch {
		case q.Has("tagging"):
			return reply(r, 200, "<Tagging><TagSet><Tag><Key>planext4u:photo-storage-generation</Key><Value>"+w.state.Config.Binding.GenerationID.String()+"</Value></Tag><Tag><Key>planext4u:photo-storage-kind</Key><Value>"+object.Kind+"</Value></Tag></TagSet></Tagging>"), nil
		case q.Has("versioning"):
			return reply(r, 200, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>"), nil
		case q.Has("policy"):
			return reply(r, 200, string(w.policies[object.Kind])), nil
		case q.Has("lifecycle"):
			return unavailable(r, "NoSuchLifecycleConfiguration"), nil
		case q.Has("replication"):
			return unavailable(r, "ReplicationConfigurationNotFoundError"), nil
		case q.Has("object-lock"):
			return reply(r, 200, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"), nil
		}
	}
	if r.URL.Path != "/"+object.Key {
		return nil, errors.New("synthetic object path escaped approved pair")
	}
	if r.Method == http.MethodGet && q.Has("retention") {
		return reply(r, 200, "<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>"+time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)+"</RetainUntilDate></Retention>"), nil
	}
	if r.Method == http.MethodGet && q.Has("legal-hold") {
		if object.HeldVersion != "" && q.Get("versionId") == object.HeldVersion {
			return reply(r, 200, "<LegalHold><Status>ON</Status></LegalHold>"), nil
		}
		return reply(r, 200, "<LegalHold><Status>OFF</Status></LegalHold>"), nil
	}
	version := q.Get("versionId")
	historical := slices.IndexFunc(object.History, func(entry media.ObjectVersionEntry) bool { return entry.VersionID == version })
	empty := sha256.Sum256(nil)
	emptyChecksum := base64.StdEncoding.EncodeToString(empty[:])
	switch r.Method {
	case http.MethodHead:
		barrier := object.Barrier && (version == "" || version == strings.ToLower(object.Kind)+"-barrier")
		anchor := object.Payload && (version == "" || version == object.Version)
		historicalPayload := historical >= 0 && !object.History[historical].DeleteMarker
		if !barrier && !anchor && !historicalPayload {
			return unavailable(r, "NoSuchKey"), nil
		}
		res := reply(r, 200, "")
		res.Header.Set("ETag", `"photo-command-etag"`)
		res.Header.Set("X-Amz-Checksum-Type", "FULL_OBJECT")
		if barrier {
			res.Header.Set("X-Amz-Version-Id", strings.ToLower(object.Kind)+"-barrier")
			res.Header.Set("Content-Type", barrierType)
			res.Header.Set("Content-Length", "0")
			res.Header.Set("X-Amz-Checksum-Sha256", emptyChecksum)
			res.Header.Set(barrierHeader, object.Seal)
		} else {
			checksum, err := hex.DecodeString(object.SHA256)
			if err != nil {
				return nil, err
			}
			if version == "" {
				version = object.Version
			}
			res.Header.Set("X-Amz-Version-Id", version)
			res.Header.Set("Content-Type", object.ContentType)
			res.Header.Set("Content-Length", strconv.FormatInt(object.SizeBytes, 10))
			res.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(checksum))
		}
		return res, nil
	case http.MethodPut:
		if w.state.TerminalErasure {
			return nil, errors.New("terminal fixture does not permit a new version")
		}
		var body []byte
		var err error
		if r.Body != nil {
			body, err = io.ReadAll(io.LimitReader(r.Body, 2))
		}
		seal := r.Header.Get(barrierHeader)
		if err != nil || len(body) != 0 || r.ContentLength != 0 || !object.Payload || object.Barrier || version != "" || r.Header.Get("If-Match") != `"photo-command-etag"` || r.Header.Get("If-None-Match") != "" || r.Header.Get("Content-Type") != barrierType || r.Header.Get("X-Amz-Checksum-Sha256") != emptyChecksum || len(seal) != 64 {
			return nil, errors.New("synthetic nonempty or unconditional barrier write refused")
		}
		object.Barrier, object.Seal = true, seal
		object.BarrierAt = time.Now().UTC()
		w.state.Puts++
		res := reply(r, 200, "")
		res.Header.Set("X-Amz-Version-Id", strings.ToLower(object.Kind)+"-barrier")
		return res, nil
	case http.MethodDelete:
		anchor := version == object.Version && object.Payload
		if (!anchor && historical < 0) || r.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
			return nil, errors.New("synthetic delete exceeded the exact version or used bypass")
		}
		if w.state.TerminalErasure {
			if w.state.Puts != 0 || w.state.Objects[0].Barrier || w.state.Objects[1].Barrier {
				return nil, errors.New("terminal fixture contains a new barrier")
			}
			if !anchor && object.History[historical].DeleteMarker {
				for _, other := range w.state.Objects {
					if other.Payload || slices.ContainsFunc(other.History, func(v media.ObjectVersionEntry) bool { return !v.DeleteMarker }) {
						return nil, errors.New("terminal fixture removed a marker before payloads")
					}
				}
			}
		} else if w.state.Puts != 2 || !w.state.Objects[0].Barrier || !w.state.Objects[1].Barrier {
			return nil, errors.New("synthetic delete preceded both barriers")
		}
		var marker bool
		if anchor {
			object.Payload = false
		} else {
			marker = object.History[historical].DeleteMarker
			object.History = slices.Delete(object.History, historical, historical+1)
		}
		w.state.Deletes++
		res := reply(r, 204, "")
		res.Header.Set("X-Amz-Version-Id", version)
		res.Header.Set("X-Amz-Delete-Marker", strconv.FormatBool(marker))
		return res, nil
	}
	return nil, errors.New("unexpected synthetic SDK operation")
}
