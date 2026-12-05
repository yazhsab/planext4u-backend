package social

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// Domain and AAD separate playback tokens from encrypted creator device context.
func (s *PostgresService) viewToken(a Actor, id string, sequence int64) (string, error) {
	payload, _ := json.Marshal(struct {
		Session, Device string
		Sequence        int64
	}{a.SessionID, deviceFingerprint(a.DeviceReference), sequence})
	key, raw, e := s.creatorDeviceCipher.seal(a.TenantID, a.Country, a.Subject, "view:"+id, string(payload), sequence)
	if e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString([]byte(key)) + "." + base64.RawURLEncoding.EncodeToString(raw), nil
}
func (s *PostgresService) checkViewToken(a Actor, id string, sequence int64, token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return false
	}
	raw, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil {
		return false
	}
	key, e := base64.RawURLEncoding.DecodeString(parts[0])
	if e != nil {
		return false
	}
	plain, e := s.creatorDeviceCipher.open(string(key), a.TenantID, a.Country, a.Subject, "view:"+id, sequence, raw)
	if e != nil {
		return false
	}
	var value struct {
		Session, Device string
		Sequence        int64
	}
	return json.Unmarshal([]byte(plain), &value) == nil && value.Session == a.SessionID && value.Device == deviceFingerprint(a.DeviceReference) && value.Sequence == sequence
}
