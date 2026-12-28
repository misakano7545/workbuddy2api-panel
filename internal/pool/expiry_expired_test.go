package pool

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/cst"
)

// TestSetExpiryBucketsOnlyTouchesBuckets：/panel/api/packages 回写只更新按日到期桶与
// 最早批次，不动 credits / creditsExpiring（它们仍归余额刷新写）。
func TestSetExpiryBucketsOnlyTouchesBuckets(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "state.json"))
	defer p.Close()
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsSnapshot("u1", CreditsSnapshot{Remain: 500, Total: 500, Expiring: 40})
	p.mu.Lock()
	p.byUID["u1"].creditsRemainder = 7
	p.mu.Unlock()

	now := time.Now()
	at2 := now.Add(2 * 24 * time.Hour)
	at5 := now.Add(5 * 24 * time.Hour)
	p.SetExpiryBuckets("u1", []ExpiryBucket{
		{Date: cst.Day(at5), ExpireAt: at5, Remain: 80},
		{Date: cst.Day(at2), ExpireAt: at2, Remain: 50},
	})
	st, _ := p.Status("u1")
	if len(st.CreditsExpiryBuckets) != 2 || st.CreditsExpiryBuckets[0].Date != cst.Day(at2) {
		t.Fatalf("buckets 未按日期升序写回: %+v", st.CreditsExpiryBuckets)
	}
	if !st.CreditsEarliestExpiry.Equal(at2) || st.CreditsEarliestRemaining != 50 {
		t.Fatalf("最早批次=%v/%d want %v/50", st.CreditsEarliestExpiry, st.CreditsEarliestRemaining, at2)
	}
	if st.Credits != 500 || st.CreditsExpiring != 40 {
		t.Fatalf("credits/creditsExpiring 不应被 packages 回写改动: %d/%d", st.Credits, st.CreditsExpiring)
	}
}

// TestExpiredBucketSkippedByDeductAndStatus：精确时刻已过期的桶不吃本地扣减，
// 也不在面板快照里显示（issue #450）。
func TestExpiredBucketSkippedByDeductAndStatus(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "state.json"))
	defer p.Close()
	p.Add(&auth.Auth{UID: "u1"})
	now := time.Now()
	at3 := now.Add(3 * 24 * time.Hour)
	// 直接塞进 entry：sanitize 会挡掉过期桶，这里模拟「写入后过期」的时间漂移。
	p.mu.Lock()
	e := p.byUID["u1"]
	e.credits = 150
	e.expiryBuckets = []ExpiryBucket{
		{Date: cst.Day(now), ExpireAt: now.Add(-time.Minute), Remain: 50},
		{Date: cst.Day(at3), ExpireAt: at3, Remain: 100},
	}
	p.mu.Unlock()

	p.NoteModelCost("u1", "m", 10, 1000)
	st, _ := p.Status("u1")
	if len(st.CreditsExpiryBuckets) != 1 || st.CreditsExpiryBuckets[0].Date != cst.Day(at3) {
		t.Fatalf("过期桶仍被展示: %+v", st.CreditsExpiryBuckets)
	}
	if st.CreditsExpiryBuckets[0].Remain != 90 {
		t.Fatalf("扣减应落到未过期桶: %+v", st.CreditsExpiryBuckets[0])
	}
	if st.CreditsEarliestRemaining != 90 || !st.CreditsEarliestExpiry.Equal(at3) {
		t.Fatalf("最早批次=%v/%d want %v/90", st.CreditsEarliestExpiry, st.CreditsEarliestRemaining, at3)
	}
}
