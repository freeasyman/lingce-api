package watch

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHashSecretIsStableSHA256(t *testing.T) {
	a := hashSecret("0123456789abcdef")
	b := hashSecret("0123456789abcdef")
	if a != b || len(a) != 64 {
		t.Fatalf("hashSecret unstable or wrong length: %q", a)
	}
	if hashSecret("0123456789abcdeg") == a {
		t.Fatal("different secrets must not collide")
	}
}

func TestRandomHexLength(t *testing.T) {
	if got := randomHex(32); len(got) != 64 {
		t.Fatalf("randomHex(32) length = %d, want 64", len(got))
	}
}

func TestBearerTokenParsing(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"Bearer abc123", "abc123"},
		{"bearer abc123", "abc123"},
		{"", ""},
		{"Basic abc", ""},
		{"Bearer ", ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/watch/heartbeat", nil)
		if c.header != "" {
			r.Header.Set("Authorization", c.header)
		}
		if got := bearerToken(r); got != c.want {
			t.Errorf("bearerToken(%q) = %q, want %q", c.header, got, c.want)
		}
	}
}

func TestBindingJSONBoundFlag(t *testing.T) {
	tenant, emp := int64(1), int64(751)
	name, empName := "灵策医院", "何眼科咨询"
	b := bindingJSON(&tenant, &emp, &name, &empName)
	if b["bound"] != true {
		t.Fatalf("bound should be true, got %v", b["bound"])
	}
	unbound := bindingJSON(nil, nil, nil, nil)
	if unbound["bound"] != false {
		t.Fatalf("bound should be false, got %v", unbound["bound"])
	}
}
