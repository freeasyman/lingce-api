package opsdashboard

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

type dateWindow struct {
	Key   string
	Start time.Time
	End   time.Time
}

func resolveWindow(raw string, now time.Time) (dateWindow, error) {
	loc := time.FixedZone("Asia/Shanghai", 8*60*60)
	today := now.In(loc)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, loc)
	end := today.AddDate(0, 0, 1)
	var start time.Time
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "today":
		raw = "today"
		start = today
	case "7d":
		raw = "7d"
		start = today.AddDate(0, 0, -6)
	case "30d":
		raw = "30d"
		start = today.AddDate(0, 0, -29)
	default:
		return dateWindow{}, fmt.Errorf("range must be today, 7d or 30d")
	}
	return dateWindow{Key: raw, Start: start, End: end}, nil
}

func (s *Store) Overview(ctx context.Context, rawRange string, now time.Time) (*Overview, error) {
	win, err := resolveWindow(rawRange, now)
	if err != nil {
		return nil, err
	}
	startDate := win.Start.Format("2006-01-02")
	endDate := win.End.Format("2006-01-02")

	out := &Overview{
		Range:       win.Key,
		StartDate:   win.Start.Format("2006-01-02"),
		EndDate:     win.End.AddDate(0, 0, -1).Format("2006-01-02"),
		GeneratedAt: now.Format(time.RFC3339),
	}

	logins, err := s.loginMetrics(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	rec, err := s.recordingMetrics(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	terminals, terminalTotal, online, err := s.terminalMetrics(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	cost, err := s.costMetrics(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	products, rankings, usageCount, productsWithUsage, err := s.productMetrics(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	inst, err := s.institutionMetrics(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	loginTrend, recTrend, costTrend, err := s.trends(ctx, win)
	if err != nil {
		return nil, err
	}
	sources, err := s.recordingSources(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}

	out.KPIs = KPIs{
		LoginPeople:        logins.people,
		LoginEvents:        logins.events,
		LoginTenants:       logins.tenants,
		RecordingTerminals: terminalTotal,
		OnlineHardware:     online,
		Recordings:         rec.total,
		RecordingTenants:   rec.tenants,
		ProductUsageCount:  usageCount,
		ProductsWithUsage:  productsWithUsage,
		AICost:             cost.Total,
		AICalls:            cost.Calls,
	}
	out.Terminals = terminals
	out.Sources = sources
	out.LoginTrend = loginTrend
	out.RecTrend = recTrend
	out.CostTrend = costTrend
	out.Cost = *cost
	out.Products = products
	out.Rankings = rankings
	out.Institutions = *inst
	return out, nil
}

type loginMetricRow struct {
	people  int
	events  int
	tenants int
}

func (s *Store) loginMetrics(ctx context.Context, startDate, endDate string) (loginMetricRow, error) {
	var r loginMetricRow
	err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(DISTINCT employee_id)::int,
			COUNT(DISTINCT tenant_id)::int
		FROM employee_login_events
		WHERE login_at >= $1::date AND login_at < $2::date
	`, startDate, endDate).Scan(&r.events, &r.people, &r.tenants)
	if err != nil {
		return r, fmt.Errorf("login metrics: %w", err)
	}
	return r, nil
}

type recordingMetricRow struct {
	total   int
	tenants int
}

func (s *Store) recordingMetrics(ctx context.Context, startDate, endDate string) (recordingMetricRow, error) {
	var r recordingMetricRow
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)::int, COUNT(DISTINCT tenant_id)::int
		FROM recordings
		WHERE created_at >= $1::date AND created_at < $2::date
	`, startDate, endDate).Scan(&r.total, &r.tenants)
	if err != nil {
		return r, fmt.Errorf("recording metrics: %w", err)
	}
	return r, nil
}

func (s *Store) recordingSources(ctx context.Context, startDate, endDate string) ([]SourceSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(source, '') AS source, COUNT(*)::int
		FROM recordings
		WHERE created_at >= $1::date AND created_at < $2::date
		GROUP BY 1
		ORDER BY 2 DESC
	`, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("recording sources: %w", err)
	}
	defer rows.Close()
	out := make([]SourceSummary, 0, 8)
	for rows.Next() {
		var source string
		var count int
		if err := rows.Scan(&source, &count); err != nil {
			return nil, err
		}
		label := recordingSourceLabels[strings.ToLower(source)]
		if label == "" {
			label = "其他来源"
		}
		out = append(out, SourceSummary{Source: source, Label: label, Count: count})
	}
	return out, rows.Err()
}

func (s *Store) terminalMetrics(ctx context.Context, startDate, endDate string) ([]TerminalSummary, int, int, error) {
	badge, err := s.countInt(ctx, `
		SELECT COUNT(DISTINCT COALESCE(r.device_id::text, 'badge:' || bd.id::text))::int
		FROM recordings r
		JOIN badge_devices bd
		  ON bd.tenant_id = r.tenant_id AND bd.employee_id = r.employee_id
		WHERE r.created_at >= $1::date AND r.created_at < $2::date
		  AND r.source IN ('smart_badge', 'badge')
		  AND bd.deleted_at IS NULL AND bd.device_type = 'badge'
	`, startDate, endDate)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("badge terminals: %w", err)
	}
	watch, err := s.countInt(ctx, `
		SELECT COUNT(DISTINCT r.device_id)::int
		FROM recordings r
		JOIN badge_devices bd ON bd.id = r.device_id
		WHERE r.created_at >= $1::date AND r.created_at < $2::date
		  AND r.device_id IS NOT NULL AND bd.device_type = 'watch' AND bd.deleted_at IS NULL
	`, startDate, endDate)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("watch terminals: %w", err)
	}
	desktop, err := s.countInt(ctx, `
		SELECT COUNT(DISTINCT COALESCE(r.tenant_id, 0)::text || ':' || COALESCE(r.employee_id, 0)::text)::int
		FROM recordings r
		WHERE r.created_at >= $1::date AND r.created_at < $2::date
		  AND r.source IN ('desktop', 'desktop_app')
	`, startDate, endDate)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("desktop terminals: %w", err)
	}
	other, err := s.countInt(ctx, `
		SELECT COUNT(DISTINCT COALESCE(r.source, '') || ':' || COALESCE(r.tenant_id, 0)::text || ':' || COALESCE(r.employee_id, 0)::text)::int
		FROM recordings r
		WHERE r.created_at >= $1::date AND r.created_at < $2::date
		  AND COALESCE(r.source, '') NOT IN ('smart_badge', 'badge', 'desktop', 'desktop_app', 'watch', 'smart_watch')
	`, startDate, endDate)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("other terminals: %w", err)
	}
	online, err := s.countInt(ctx, `
		SELECT COUNT(*)::int
		FROM badge_devices
		WHERE deleted_at IS NULL
		  AND device_type IN ('badge', 'watch')
		  AND last_online_at >= NOW() - INTERVAL '15 minutes'
	`)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("online hardware: %w", err)
	}
	terminals := []TerminalSummary{
		{Type: "badge", Label: "智能工牌", Count: badge},
		{Type: "watch", Label: "智能手表", Count: watch},
		{Type: "desktop", Label: "桌面端录音器", Count: desktop},
		{Type: "other", Label: "其他录音设备", Count: other},
	}
	return terminals, badge + watch + desktop + other, online, nil
}

func (s *Store) countInt(ctx context.Context, query string, args ...any) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) trends(ctx context.Context, win dateWindow) ([]LoginTrendPoint, []RecTrendPoint, []CostTrendPoint, error) {
	startDate := win.Start.Format("2006-01-02")
	endDate := win.End.Format("2006-01-02")
	days := make([]string, 0, 31)
	for day := win.Start; day.Before(win.End); day = day.AddDate(0, 0, 1) {
		days = append(days, day.Format("2006-01-02"))
	}

	loginRows, err := s.pool.Query(ctx, `
		SELECT TO_CHAR(login_at, 'YYYY-MM-DD'), COUNT(*)::int,
		       COUNT(DISTINCT employee_id)::int, COUNT(DISTINCT tenant_id)::int
		FROM employee_login_events
		WHERE login_at >= $1::date AND login_at < $2::date
		GROUP BY 1 ORDER BY 1
	`, startDate, endDate)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("login trend: %w", err)
	}
	loginByDay := map[string]LoginTrendPoint{}
	for loginRows.Next() {
		var p LoginTrendPoint
		if err := loginRows.Scan(&p.Date, &p.Events, &p.People, &p.Tenants); err != nil {
			loginRows.Close()
			return nil, nil, nil, err
		}
		loginByDay[p.Date] = p
	}
	loginRows.Close()
	loginTrend := make([]LoginTrendPoint, 0, len(days))
	for _, day := range days {
		p := loginByDay[day]
		p.Date = day
		loginTrend = append(loginTrend, p)
	}

	recRows, err := s.pool.Query(ctx, `
		SELECT TO_CHAR(created_at, 'YYYY-MM-DD'), COUNT(*)::int, COUNT(DISTINCT tenant_id)::int
		FROM recordings
		WHERE created_at >= $1::date AND created_at < $2::date
		GROUP BY 1 ORDER BY 1
	`, startDate, endDate)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("recording trend: %w", err)
	}
	recByDay := map[string]RecTrendPoint{}
	for recRows.Next() {
		var p RecTrendPoint
		if err := recRows.Scan(&p.Date, &p.Recordings, &p.Tenants); err != nil {
			recRows.Close()
			return nil, nil, nil, err
		}
		recByDay[p.Date] = p
	}
	recRows.Close()
	recTrend := make([]RecTrendPoint, 0, len(days))
	for _, day := range days {
		p := recByDay[day]
		p.Date = day
		recTrend = append(recTrend, p)
	}

	costRows, err := s.pool.Query(ctx, `
		SELECT TO_CHAR(created_at AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD'),
		       COUNT(*)::int, COALESCE(SUM(total_cost), 0)::float8
		FROM gateway_call_records
		WHERE created_at >= ($1::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		  AND created_at < ($2::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		GROUP BY 1 ORDER BY 1
	`, startDate, endDate)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cost trend: %w", err)
	}
	costByDay := map[string]CostTrendPoint{}
	for costRows.Next() {
		var p CostTrendPoint
		if err := costRows.Scan(&p.Date, &p.Calls, &p.Cost); err != nil {
			costRows.Close()
			return nil, nil, nil, err
		}
		costByDay[p.Date] = p
	}
	costRows.Close()
	costTrend := make([]CostTrendPoint, 0, len(days))
	for _, day := range days {
		p := costByDay[day]
		p.Date = day
		costTrend = append(costTrend, p)
	}
	return loginTrend, recTrend, costTrend, nil
}
