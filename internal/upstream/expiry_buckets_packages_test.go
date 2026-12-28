package upstream

import (
	"testing"
	"time"
)

// TestExpiryBucketsFromPackages：按自然日（UTC+8）聚合，跳过零剩余 / 无到期 / 已过期包。
func TestExpiryBucketsFromPackages(t *testing.T) {
	now := time.Now()
	day1 := now.Add(24 * time.Hour)
	day3 := now.Add(72 * time.Hour)
	packs := []CreditPackage{
		{Name: "a", Remain: 30, ExpiresAt: day1.UnixMilli()},
		{Name: "b", Remain: 20, ExpiresAt: day1.UnixMilli()},
		{Name: "c", Remain: 70, ExpiresAt: day3.UnixMilli()},
		{Name: "zero", Remain: 0, ExpiresAt: day3.UnixMilli()},
		{Name: "no-expiry", Remain: 500},
		{Name: "expired", Remain: 10, ExpiresAt: now.Add(-time.Hour).UnixMilli()},
	}
	bs := ExpiryBucketsFromPackages(packs, now)
	if len(bs) != 2 {
		t.Fatalf("want 2 buckets, got %+v", bs)
	}
	if bs[0].Date >= bs[1].Date {
		t.Fatalf("未按日期升序: %+v", bs)
	}
	if bs[0].Remain != 50 || bs[1].Remain != 70 {
		t.Fatalf("同日包未合并或脏包未跳过: %+v", bs)
	}
}
