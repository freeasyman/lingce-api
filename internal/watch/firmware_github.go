// firmware_github.go 固件的唯一来源：仓库的 GitHub Release（保留所有版本，后台显式选版本）。
//
// 一个 release = 一个版本（tag 即版本号）；附件约定：
//   lingce-watch-<test|release>-app.bin      OTA 用的 app 镜像
//   lingce-watch-<test|release>-factory.bin  出厂整包（USB 整机烧录用，可选）
//   lingce-watch-<test|release>-app.sig      OTA 签名（可选）
// 同步为后台任务（慢网络下附件下载很慢），状态可查；新版本落草稿，已发布/暂停/退役的记录不动。

package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

//
// 一个 release = 一个版本（tag 即版本号，如 v1.0.0）；release 里挂两档的产物：
//
//	lingce-watch-<variant>-app.bin       OTA 用的 app 镜像（variant = test / release）
//	lingce-watch-<variant>-factory.bin   出厂整包（USB 整机烧录用，可选）
//	lingce-watch-<variant>-app.sig       OTA 签名（base64，可选）
//
// 同步时把每个 release 的两档都收进来（已是已发布/暂停/退役的记录不动），
// 新版先落草稿，运营核对后再发布；旧版本保留，烧录时可以显式选。

// GitHubConfig 是固件仓库的 GitHub 配置。
type GitHubConfig struct {
	Owner string
	Repo  string
	Token string
	API   string
}

// SetGitHubSync 注入固件仓库（GitHub Release）配置。
func (h *Handler) SetGitHubSync(cfg GitHubConfig) {
	h.github = &cfg
}

// ghRelease / ghAsset 是 GitHub Release 接口里用到的字段。
type ghRelease struct {
	TagName string    `json:"tag_name"`
	Name    string    `json:"name"`
	Body    string    `json:"body"`
	Draft   bool      `json:"draft"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url"`
}

// apiBase 返回 GitHub API 根（默认 https://api.github.com）。
func (g *GitHubConfig) apiBase() string {
	if strings.TrimSpace(g.API) != "" {
		return strings.TrimRight(strings.TrimSpace(g.API), "/")
	}
	return "https://api.github.com"
}

// do 发一个 GitHub API 请求并读完响应体（最多 64MB）。
func (g *GitHubConfig) do(ctx context.Context, url, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(g.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(g.Token))
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "lingce-api")
	// 资产下载走 GitHub 的 CDN，慢网络下 11MB 可能要好几分钟；单请求超时放宽到 10 分钟。
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("github %s: %s %s", url, resp.Status, strings.TrimSpace(string(body)))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// listReleases 拉最近的 release（新→旧）。
func (g *GitHubConfig) listReleases(ctx context.Context) ([]ghRelease, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=30", g.apiBase(), g.Owner, g.Repo)
	body, err := g.do(ctx, url, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	var out []ghRelease
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析 release 列表失败: %w", err)
	}
	return out, nil
}

// downloadAsset 下载一个 release 附件（二进制）。
func (g *GitHubConfig) downloadAsset(ctx context.Context, url string) ([]byte, error) {
	return g.do(ctx, url, "application/octet-stream")
}

// parseFirmwareAsset 从附件名识别 (variant, kind)：kind = app / factory / sig。
func parseFirmwareAsset(name string) (string, string, bool) {
	l := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasSuffix(l, "-test-app.bin"):
		return "test", "app", true
	case strings.HasSuffix(l, "-test-factory.bin"):
		return "test", "factory", true
	case strings.HasSuffix(l, "-test-app.sig"):
		return "test", "sig", true
	case strings.HasSuffix(l, "-release-app.bin"):
		return "release", "app", true
	case strings.HasSuffix(l, "-release-factory.bin"):
		return "release", "factory", true
	case strings.HasSuffix(l, "-release-app.sig"):
		return "release", "sig", true
	}
	return "", "", false
}

// sha256Hex 计算十六进制 sha256。
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// syncState 是后台同步任务的进度（内存里；重启后重新同步即可）。
type syncState struct {
	mu         sync.Mutex
	running    bool
	startedAt  time.Time
	finishedAt time.Time
	releases   int
	synced     int
	skipped    int
	lastError  string
}

// syncStateSnapshot 是给接口看的快照。
type syncStateSnapshot struct {
	Running    bool   `json:"running"`
	Releases   int    `json:"releases"`
	Synced     int    `json:"synced"`
	Skipped    int    `json:"skipped"`
	LastError  string `json:"last_error,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// snapshot 组装当前同步状态。
func (s *syncState) snapshot() syncStateSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := syncStateSnapshot{Running: s.running, Releases: s.releases, Synced: s.synced, Skipped: s.skipped, LastError: s.lastError}
	if !s.startedAt.IsZero() {
		out.StartedAt = s.startedAt.Format(time.RFC3339)
	}
	if !s.finishedAt.IsZero() {
		out.FinishedAt = s.finishedAt.Format(time.RFC3339)
	}
	return out
}

// SyncFirmware 触发一次后台同步：立即返回，真正下载在后台跑（慢网络下要很久，
// 不能绑在 HTTP 请求里）。同一时间只允许一个同步任务。
func (h *Handler) SyncFirmware(w http.ResponseWriter, r *http.Request) {
	if !isAdmin(r) {
		httputil.WriteForbidden(w, "only admin can sync firmware")
		return
	}
	if h.github == nil || h.github.Owner == "" || h.github.Repo == "" {
		httputil.WriteBadRequest(w, "未配置固件仓库：watch.github_owner / watch.github_repo")
		return
	}
	h.sync.mu.Lock()
	if h.sync.running {
		h.sync.mu.Unlock()
		httputil.WriteSuccess(w, map[string]any{"started": false, "running": true})
		return
	}
	h.sync.running = true
	h.sync.startedAt = time.Now()
	h.sync.finishedAt = time.Time{}
	h.sync.lastError = ""
	h.sync.synced = 0
	h.sync.skipped = 0
	h.sync.releases = 0
	h.sync.mu.Unlock()
	go h.runFirmwareSync()
	httputil.WriteSuccess(w, map[string]any{"started": true, "running": true})
}

// SyncFirmwareStatus 查询后台同步的进度/结果。
func (h *Handler) SyncFirmwareStatus(w http.ResponseWriter, r *http.Request) {
	if !isAdmin(r) {
		httputil.WriteForbidden(w, "only admin can view firmware sync status")
		return
	}
	httputil.WriteSuccess(w, h.sync.snapshot())
}

// runFirmwareSync 是后台同步本体：把 release 的两档产物下载并写入固件表。
func (h *Handler) runFirmwareSync() {
	ctx := context.Background()
	defer func() {
		h.sync.mu.Lock()
		h.sync.running = false
		h.sync.finishedAt = time.Now()
		h.sync.mu.Unlock()
	}()
	releases, synced, skipped, err := h.doSync(ctx)
	h.sync.mu.Lock()
	h.sync.releases = releases
	h.sync.synced = synced
	h.sync.skipped = skipped
	if err != nil {
		h.sync.lastError = err.Error()
	}
	h.sync.mu.Unlock()
}

// doSync 是同步的核心：拉 release 列表，并行下载两档产物，写固件表（新版本草稿）。
func (h *Handler) doSync(ctx context.Context) (releases, synced, skipped int, err error) {
	if h.github == nil {
		return 0, 0, 0, errors.New("github not configured")
	}
	rels, err := h.github.listReleases(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	type bundle struct {
		app     *ghAsset
		factory *ghAsset
		sig     *ghAsset
	}
	type variantTask struct {
		version string
		variant string
		b       *bundle
		body    string
	}
	var tasks []variantTask
	for i := range rels {
		rel := &rels[i]
		version := strings.TrimSpace(rel.TagName)
		if version == "" {
			continue
		}
		bundles := map[string]*bundle{}
		for j := range rel.Assets {
			a := &rel.Assets[j]
			variant, kind, ok := parseFirmwareAsset(a.Name)
			if !ok {
				continue
			}
			b := bundles[variant]
			if b == nil {
				b = &bundle{}
				bundles[variant] = b
			}
			switch kind {
			case "app":
				b.app = a
			case "factory":
				b.factory = a
			case "sig":
				b.sig = a
			}
		}
		for _, variant := range []string{"test", "release"} {
			if b := bundles[variant]; b != nil && b.app != nil {
				tasks = append(tasks, variantTask{version: version, variant: variant, b: b, body: rel.Body})
			}
		}
	}
	var mu sync.Mutex
	sem := make(chan struct{}, 1)
	var wg sync.WaitGroup
	for _, t := range tasks {
		wg.Add(1)
		go func(t variantTask) {
			defer wg.Done()
			type dl struct {
				a    *ghAsset
				kind string
			}
			data := map[string][]byte{}
			var derr error
			var dm sync.Mutex
			var dwg sync.WaitGroup
			for _, d := range []dl{{t.b.app, "app"}, {t.b.factory, "factory"}, {t.b.sig, "sig"}} {
				if d.a == nil {
					continue
				}
				dwg.Add(1)
				go func(d dl) {
					defer dwg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					b, perr := h.github.downloadAsset(ctx, d.a.URL)
					dm.Lock()
					defer dm.Unlock()
					if perr != nil {
						if derr == nil {
							derr = perr
						}
						return
					}
					data[d.kind] = b
				}(d)
			}
			dwg.Wait()
			if derr != nil || len(data["app"]) == 0 {
				mu.Lock()
				skipped++
				mu.Unlock()
				return
			}
			sig := strings.TrimSpace(string(data["sig"]))
			if uerr := h.upsertSyncedFirmware(ctx, t.version, t.variant, t.b.app.Name, data["app"], data["factory"], sig, t.body); uerr != nil {
				mu.Lock()
				skipped++
				mu.Unlock()
				return
			}
			mu.Lock()
			synced++
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	return len(rels), synced, skipped, nil
}

// upsertSyncedFirmware 写入一条同步来的固件记录：同版本同类型不存在就插草稿；
// 已存在则只在草稿状态更新（已发布/暂停/退役的记录保持不动，旧版本保留）。
func (h *Handler) upsertSyncedFirmware(ctx context.Context, version, variant, filename string, app, factory []byte, sig, notes string) error {
	sha := sha256Hex(app)
	factorySHA := ""
	if len(factory) > 0 {
		factorySHA = sha256Hex(factory)
	}
	var id int64
	var status string
	err := h.pool.QueryRow(ctx, `
		SELECT id, status FROM watch_firmware WHERE version = $1 AND variant = $2 ORDER BY id DESC LIMIT 1
	`, version, variant).Scan(&id, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = h.pool.Exec(ctx, `
			INSERT INTO watch_firmware
				(version, model, channel, variant, size, sha256, signature, filename, notes, status,
				 data, factory_data, factory_sha256, factory_size)
			VALUES ($1, 'watch', 'stable', $2, $3, $4, $5, $6, $7, 'draft',
			        $8, $9, $10, $11)
		`, version, variant, len(app), sha, sig, filename, notes, app, factory, factorySHA, len(factory))
		return err
	}
	if err != nil {
		return err
	}
	if status != "draft" {
		return nil
	}
	_, err = h.pool.Exec(ctx, `
		UPDATE watch_firmware
		SET size = $2, sha256 = $3, signature = $4, filename = $5, notes = $6,
		    data = $7, factory_data = $8, factory_sha256 = $9, factory_size = $10
		WHERE id = $1
	`, id, len(app), sha, sig, filename, notes, app, factory, factorySHA, len(factory))
	return err
}
