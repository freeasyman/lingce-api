package complianceguard

import "testing"

func TestParseOverviewPeriod(t *testing.T) {
	period, err := parseOverviewPeriod("")
	if err != nil || period != nil {
		t.Fatalf("empty period = %#v %v, want nil,nil", period, err)
	}
	period, err = parseOverviewPeriod(" 2026-12 ")
	if err != nil || period == nil {
		t.Fatalf("period 2026-12 = %#v %v", period, err)
	}
	if got := period.start.Format("2006-01-02 15:04"); got != "2026-12-01 00:00" {
		t.Fatalf("period start = %s", got)
	}
	if got := period.end.Format("2006-01-02 15:04"); got != "2027-01-01 00:00" {
		t.Fatalf("period end = %s", got)
	}
	for _, invalid := range []string{"2026-13", "2026-1", "2026-12-01", "abc"} {
		if _, err := parseOverviewPeriod(invalid); err == nil {
			t.Fatalf("period %q should be rejected", invalid)
		}
	}
}

func TestRecentCheckItemsConditionParameters(t *testing.T) {
	query, args := recentCheckItemsCondition(7, "confirmed")
	if query == "" || len(args) != 1 || args[0] != int64(7) {
		t.Fatalf("confirmed query args = %q %#v", query, args)
	}
	query, args = recentCheckItemsCondition(7, "pending")
	if query == "" || len(args) != 2 || args[0] != int64(7) || args[1] != "pending" {
		t.Fatalf("pending query args = %q %#v", query, args)
	}
}
