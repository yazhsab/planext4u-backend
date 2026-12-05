package adminshell

import "testing"

func TestAdminHTTPOriginsRequireExplicitDevelopmentAndLoopback(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		origin      string
		development bool
		allowed     bool
	}{
		{"https://admin.planext4u.net", false, true},
		{"http://localhost:4173", false, false},
		{"http://127.0.0.1:4173", false, false},
		{"http://localhost:4173", true, true},
		{"http://127.0.0.1:4173", true, true},
		{"http://[::1]:4173", true, true},
		{"http://admin.planext4u.net", true, false},
		{"http://localhost.evil.test:4173", true, false},
		{"http://192.168.1.10:4173", true, false},
		{"http://user@localhost:4173", true, false},
		{"https://user:secret@admin.planext4u.net", false, false},
		{"http://localhost:4173/path", true, false},
		{"http://localhost:4173?q=x", true, false},
		{"http://localhost:4173#fragment", true, false},
	} {
		if actual := validAdminOrigin(test.origin, test.development); actual != test.allowed {
			t.Errorf("origin=%s development=%v allowed=%v, want %v", test.origin, test.development, actual, test.allowed)
		}
	}
}
