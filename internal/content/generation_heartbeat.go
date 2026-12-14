package content

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// genKeyCtxKey 把"本次生成的幂等键"放进 context，供底层扣费读取。
// 幂等键来自客户端请求（request_id / Idempotency-Key）：同一次点击的重试共用一个键，
// 新的一次点击得到新键——这样"重试不重复扣、重新生成一定扣"。
type genKeyCtxKeyType struct{}

var genKeyCtxKey genKeyCtxKeyType

func withGenerationKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, genKeyCtxKey, key)
}

func generationKeyFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(genKeyCtxKey).(string); ok {
		return v
	}
	return ""
}

// generationHeartbeatInterval：生成中的任务每隔这么久刷新一次 updated_at，
// 让"残留状态清理"的时间窗（5 分钟）不会被长任务误伤。
// 单张图最坏 2×300s，文案最坏 2×180s —— 30 秒心跳足够。
const generationHeartbeatInterval = 30 * time.Second

// startGenerationHeartbeat 在后台任务运行期间定期 touch 状态行；返回 stop 用于结束时停止。
func (s *Service) startGenerationHeartbeat(ctx context.Context, tenantID, contentID int64, stage string, shot int) func() {
	if s == nil || s.store == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(generationHeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.store.setContentGenerationStatus(ctx, tenantID, contentID, stage, shot); err != nil {
					slog.Warn("generation heartbeat failed", "content_id", contentID, "error", err)
				}
			}
		}
	}()
	return func() { close(done) }
}

// generationKeyOrDefault：优先用客户端给的请求键（重试幂等），没有才退化成新键。
func generationKeyOrDefault(key string) string {
	if k := strings.TrimSpace(key); k != "" {
		return k
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}
