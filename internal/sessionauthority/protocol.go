// Package sessionauthority carries a minimal, fresh gateway-to-identity decision.
// It never carries a bearer token, provider assertion, contact, profile or device.
package sessionauthority

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"time"
)

const Path = "/internal/v1/session-authority"
const SignatureHeader = "X-Planext4u-Session-Authority"
const Version = "p4u-current-session-v1"
const Lifetime = 2 * time.Second
const MaxBody = 8 << 10

var ErrInvalid = errors.New("invalid current session authority configuration")
var ErrDenied = errors.New("current session authority denied")
var ErrUnavailable = errors.New("current session authority unavailable")
var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var country = regexp.MustCompile(`^[A-Z]{2}$`)
var noncePattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

type Scope struct {
	TenantID  string `json:"tenant_id"`
	SubjectID string `json:"subject_id"`
	SessionID string `json:"session_id"`
	Country   string `json:"country"`
}

func (s Scope) Valid() bool {
	return identifier.MatchString(s.TenantID) && identifier.MatchString(s.SubjectID) && identifier.MatchString(s.SessionID) && country.MatchString(s.Country)
}

type Decision struct {
	Scope      Scope     `json:"scope"`
	Allowed    bool      `json:"allowed"`
	Roles      []string  `json:"roles"`
	ValidUntil time.Time `json:"valid_until"`
}
type request struct {
	Version  string `json:"version"`
	Kind     string `json:"kind"`
	Nonce    string `json:"nonce"`
	Scope    Scope  `json:"scope"`
	Issued   int64  `json:"issued_at_ms"`
	Deadline int64  `json:"deadline_ms"`
}
type response struct {
	Version  string   `json:"version"`
	Kind     string   `json:"kind"`
	Nonce    string   `json:"nonce"`
	Observed int64    `json:"observed_at_ms"`
	State    string   `json:"state"`
	Decision Decision `json:"decision"`
}

func keyValid(key []byte) bool { return len(key) >= 32 && len(key) <= 64 }
func RolesValid(roles []string) bool {
	if len(roles) < 1 || len(roles) > 4 {
		return false
	}
	seen := map[string]bool{}
	for _, r := range roles {
		if seen[r] || r != "CUSTOMER" && r != "VENDOR" && r != "RIDER" && r != "ADMIN" {
			return false
		}
		seen[r] = true
	}
	return true
}
func digest(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
func sign(key []byte, purpose string, raw []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(purpose + "\n"))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}
func requestSignature(key, body []byte) string {
	return sign(key, "p4u-current-session-request-v1", []byte("POST\n"+Path+"\n"+digest(body)))
}
func responseSignature(key []byte, requestSig string, status int, body []byte) string {
	return sign(key, "p4u-current-session-response-v1", []byte(requestSig+"\n"+strconv.Itoa(status)+"\n"+digest(body)))
}
func decode(raw []byte, value any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(value) == nil && d.Decode(new(any)) == io.EOF
}
func fresh(r request, now time.Time) bool {
	at := now.UnixMilli()
	return r.Issued > 0 && r.Version == Version && noncePattern.MatchString(r.Nonce) && r.Deadline > r.Issued && r.Deadline-r.Issued <= Lifetime.Milliseconds() && at < r.Deadline && r.Issued <= at+time.Second.Milliseconds() && (r.Kind == "CHECK" && r.Scope.Valid() || r.Kind == "READY" && r.Scope == (Scope{}))
}
func newRequest(kind string, scope Scope, now time.Time) (request, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return request{}, ErrUnavailable
	}
	return request{Version: Version, Kind: kind, Nonce: hex.EncodeToString(nonce[:]), Scope: scope, Issued: now.UnixMilli(), Deadline: now.Add(Lifetime).UnixMilli()}, nil
}
