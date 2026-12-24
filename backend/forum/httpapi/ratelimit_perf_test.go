package httpapi

import (
	"testing"
	"time"
)

// TestRateLimiterLargeWindowRing 驗證環狀佇列在大型 limit 下仍維持精確的
// 滑動視窗語意，且淘汰後追加不會破壞時間順序或 Retry-After。
func TestRateLimiterLargeWindowRing(t *testing.T) {
	t.Run("六萬筆額度", func(t *testing.T) {
		rl := NewRateLimiter(60000, time.Minute)
		now := time.Unix(1000, 0)
		rl.setClock(func() time.Time { return now })

		for i := 0; i < 60000; i++ {
			allowed, retry := rl.Allow("ip")
			if !allowed || retry != 0 {
				t.Fatalf("第 %d 次：allowed=%v retry=%v", i+1, allowed, retry)
			}
		}
		allowed, retry := rl.Allow("ip")
		if allowed {
			t.Fatal("超過 60000 次仍被放行")
		}
		if retry != time.Minute {
			t.Fatalf("retry = %v, want 1m", retry)
		}

		now = now.Add(time.Minute + time.Nanosecond)
		if allowed, _ := rl.Allow("ip"); !allowed {
			t.Fatal("視窗滑過後應重新放行")
		}
	})

	t.Run("部分淘汰後追加仍保持順序", func(t *testing.T) {
		rl := NewRateLimiter(4, 10*time.Second)
		now := time.Unix(2000, 0)
		rl.setClock(func() time.Time { return now })

		for i := 0; i < 4; i++ {
			if allowed, _ := rl.Allow("ip"); !allowed {
				t.Fatalf("暖身第 %d 次被拒", i+1)
			}
			now = now.Add(time.Second)
		}
		now = time.Unix(2011, 0) // cutoff=2001：ts=2000、2001 過期，2002、2003 保留
		if allowed, _ := rl.Allow("ip"); !allowed {
			t.Fatal("淘汰兩筆後應可追加")
		}
		now = now.Add(100 * time.Millisecond)
		if allowed, _ := rl.Allow("ip"); !allowed {
			t.Fatal("淘汰兩筆後第二次追加應可通過")
		}
		now = now.Add(100 * time.Millisecond)
		allowed, retry := rl.Allow("ip")
		if allowed {
			t.Fatal("第四筆仍應在視窗內")
		}
		// 最老仍在視窗內的是 2002，retry = 2012 - 2011.2 = 0.8s
		if retry != 800*time.Millisecond {
			t.Fatalf("retry = %v, want 800ms", retry)
		}
	})
}

// BenchmarkAllowLargeWindow 模擬高 QPS 下、大額度滑動視窗的穩態 Allow 路徑。
func BenchmarkAllowLargeWindow(b *testing.B) {
	rl := NewRateLimiter(60000, time.Minute)
	now := time.Unix(3000, 0)
	rl.setClock(func() time.Time { return now })
	for i := 0; i < 60000; i++ {
		now = now.Add(1001 * time.Microsecond)
		rl.Allow("ip")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now = now.Add(1001 * time.Microsecond)
		rl.Allow("ip")
	}
}
