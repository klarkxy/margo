package providerurl

import "testing"

func TestValidateRejectsQueryAndFragment(t *testing.T) {
	cases := []struct {
		raw     string
		wantErr bool
	}{
		{"https://api.openai.com/v1", false},
		{"http://127.0.0.1:3425/v1", false},
		{"http://localhost:8080/v1", false},
		{"http://example.com/v1", true},
		{"https://user:pass@api.openai.com/v1", true},
		{"https://api.example.com/v1?api-version=2025-01", true},
		{"http://127.0.0.1:3425/v1#local", true},
	}
	for _, tc := range cases {
		_, err := Validate(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("Validate(%q) err=%v, wantErr=%v", tc.raw, err, tc.wantErr)
		}
	}
}

func TestValidateRejectsEmptyQueryAndFragment(t *testing.T) {
	for _, raw := range []string{
		"https://api.openai.com/v1?",
		"https://api.openai.com/v1#",
		"http://127.0.0.1:3425/v1?#",
	} {
		if _, err := Validate(raw); err == nil {
			t.Fatalf("expected Validate(%q) to fail", raw)
		}
	}
}
