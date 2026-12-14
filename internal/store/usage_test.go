package store

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestUsageReport(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var us []*User
			for range 2 {
				u := &User{Email: NewID() + "@example.com", Role: "operator"}
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
				us = append(us, u)
			}
			mA, mB := "a-"+NewID(), "b-"+NewID()
			rec := func(e UsageEvent) {
				t.Helper()
				if err := s.RecordUsage(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			// Concurrent first writes for one key must all count.
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := s.RecordUsage(ctx, UsageEvent{UserID: us[0].ID, Model: mA, Source: UsageChat, Input: 100, Output: 10, CacheRead: 40}); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			rec(UsageEvent{UserID: us[0].ID, Model: mB, Source: UsageCode, Input: 7, Output: 3})
			rec(UsageEvent{UserID: us[1].ID, Model: mA, Source: UsageCode, Input: 1000, Output: 1})
			rec(UsageEvent{UserID: us[1].ID, Model: mA, Source: UsageCode}) // no tokens: not counted

			if n, _ := s.UsageToday(ctx, us[0].ID); n != 4*110+10 {
				t.Fatalf("budget total = %d, want %d", n, 4*110+10)
			}
			today := Day(time.Now())
			q := UsageQuery{From: today, To: today, UserID: us[0].ID, By: "model"}
			rows, err := s.UsageReport(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 || rows[0].Key != mA || rows[0].Model != mA || rows[0].Requests != 4 || rows[0].Input != 400 || rows[0].Output != 40 || rows[0].CacheRead != 160 {
				t.Fatalf("by model: %+v", rows)
			}
			if rows[1].Key != mB || rows[1].Requests != 1 || rows[1].Input != 7 {
				t.Fatalf("by model: %+v", rows[1])
			}
			rows, err = s.UsageReport(ctx, UsageQuery{From: today, To: today, Model: mA, By: "user"})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]UsageRow{}
			for _, r := range rows {
				got[r.Key] = r
			}
			if len(rows) != 2 || got[us[0].ID].Input != 400 || got[us[1].ID].Input != 1000 || got[us[1].ID].Requests != 1 || got[us[1].ID].Model != mA {
				t.Fatalf("by user: %+v", rows)
			}
			rows, err = s.UsageReport(ctx, UsageQuery{From: today, To: today, UserID: us[0].ID, Source: UsageCode, By: "source"})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Key != UsageCode || rows[0].Model != mB {
				t.Fatalf("by source: %+v", rows)
			}
			rows, err = s.UsageReport(ctx, UsageQuery{From: today, To: today, UserID: us[0].ID, By: "day"})
			if err != nil || len(rows) != 2 || rows[0].Key != today {
				t.Fatalf("by day: %+v %v", rows, err)
			}
			yesterday := Day(time.Now().AddDate(0, 0, -1))
			if rows, err := s.UsageReport(ctx, UsageQuery{From: yesterday, To: yesterday, UserID: us[0].ID, By: "day"}); err != nil || len(rows) != 0 {
				t.Fatalf("out of range: %+v %v", rows, err)
			}
			if _, err := s.UsageReport(ctx, UsageQuery{From: today, To: today, By: "user_id; DROP TABLE users"}); err == nil {
				t.Fatal("an unknown grouping must be refused")
			}
		})
	}
}
