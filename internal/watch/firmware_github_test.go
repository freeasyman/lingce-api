package watch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestParseFirmwareAsset 校验 release 附件命名约定（variant / kind）。
func TestParseFirmwareAsset(t *testing.T) {
	cases := []struct {
		name, variant, kind string
		ok                  bool
	}{
		{"lingce-watch-test-app.bin", "test", "app", true},
		{"lingce-watch-test-factory.bin", "test", "factory", true},
		{"lingce-watch-test-app.sig", "test", "sig", true},
		{"lingce-watch-release-app.bin", "release", "app", true},
		{"lingce-watch-release-factory.bin", "release", "factory", true},
		{"lingce-watch-release-app.sig", "release", "sig", true},
		{"lingce-watch-v1.0.0-release-factory.bin", "release", "factory", true},
		{"source.zip", "", "", false},
		{"lingce-watch-app.bin", "", "", false},
	}
	for _, c := range cases {
		v, k, ok := parseFirmwareAsset(c.name)
		if ok != c.ok || v != c.variant || k != c.kind {
			t.Errorf("parseFirmwareAsset(%q) = (%q,%q,%v), want (%q,%q,%v)", c.name, v, k, ok, c.variant, c.kind, c.ok)
		}
	}
}

// TestGitHubListReleasesAndDownload 用 mock 服务器验证 release 列表与附件下载。
func TestGitHubListReleasesAndDownload(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no auth", http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`[{"tag_name":"v1.0.0","body":"notes","assets":[{"id":1,"name":"lingce-watch-test-app.bin","url":"` + "http://" + r.Host + `/asset/1"}]}]`))
	})
	mux.HandleFunc("/asset/1", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("BIN"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	g := &GitHubConfig{Owner: "o", Repo: "r", Token: "tok", API: srv.URL}
	rels, err := g.listReleases(context.Background())
	if err != nil || len(rels) != 1 || rels[0].TagName != "v1.0.0" || len(rels[0].Assets) != 1 {
		t.Fatalf("listReleases = %+v, err=%v", rels, err)
	}
	data, err := g.downloadAsset(context.Background(), rels[0].Assets[0].URL)
	if err != nil || string(data) != "BIN" {
		t.Fatalf("downloadAsset = %q, err=%v", data, err)
	}
}
