package onboardingreward

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
)

// Keys are server configuration, never DTOs. Retain verification keys while
// durable authorizations remain pending; DeviceKey is a separate stable key so
// rotating a signing key cannot reset device eligibility.
type Keys struct {
	DeviceKey           []byte
	CurrentSigningKeyID string
	SigningKeys         map[string][]byte
}
type rewardKeys struct {
	device  []byte
	current string
	signing map[string][]byte
}

func loadKeys(in Keys) (rewardKeys, error) {
	if len(in.DeviceKey) != 32 || !regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`).MatchString(in.CurrentSigningKeyID) || len(in.SigningKeys) < 1 || len(in.SigningKeys) > 8 {
		return rewardKeys{}, ErrInvalid
	}
	out := rewardKeys{device: append([]byte(nil), in.DeviceKey...), current: in.CurrentSigningKeyID, signing: map[string][]byte{}}
	for id, k := range in.SigningKeys {
		if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`).MatchString(id) || len(k) != 32 {
			return rewardKeys{}, ErrInvalid
		}
		out.signing[id] = append([]byte(nil), k...)
	}
	if len(out.signing[out.current]) != 32 {
		return rewardKeys{}, ErrInvalid
	}
	return out, nil
}
func (k rewardKeys) deviceHash(tenant, device string) string {
	m := hmac.New(sha256.New, k.device)
	m.Write([]byte("p4u-registration-device-v1\x00" + tenant + "\x00" + device))
	return hex.EncodeToString(m.Sum(nil))
}
func (k rewardKeys) seal(v completionTerms) string {
	raw, _ := json.Marshal(v)
	m := hmac.New(sha256.New, k.signing[v.SigningKeyID])
	m.Write([]byte("p4u-registration-completion-v1\x00"))
	m.Write(raw)
	return hex.EncodeToString(m.Sum(nil))
}
func (k rewardKeys) verify(v completionTerms, seal string) bool {
	if len(k.signing[v.SigningKeyID]) != 32 {
		return false
	}
	actual, e := hex.DecodeString(seal)
	if e != nil {
		return false
	}
	expected, _ := hex.DecodeString(k.seal(v))
	return hmac.Equal(actual, expected)
}
func digest(v string) string { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }
