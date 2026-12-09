package events

import (
	"sync"
	"testing"
	"time"
)

// 收取 n 条事件(队列已缓冲,直接读);超时视为缺陷。
func collect(t *testing.T, ch <-chan Event, n int) []Event {
	t.Helper()
	var got []Event
	deadline := time.After(2 * time.Second)
	for len(got) < n {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("队列在收满 %d 条前被关闭(已收 %d)", n, len(got))
			}
			got = append(got, ev)
		case <-deadline:
			t.Fatalf("收取事件超时: 期望 %d 条, 实得 %d 条", n, len(got))
		}
	}
	return got
}

// 扇出与顺序:两个订阅者各自按 Seq 递增收齐全部事件。
func TestPublishOrderAndFanout(t *testing.T) {
	bus := New()
	a, b := bus.Subscribe(0), bus.Subscribe(0)
	for i := 0; i < 5; i++ {
		bus.Publish("attempt_failed", "h:22", i)
	}
	for _, sub := range []*Subscription{a, b} {
		got := collect(t, sub.C(), 5)
		for i, ev := range got {
			if ev.Seq != uint64(i+1) {
				t.Fatalf("Seq 应严格递增, 第 %d 条得 %d", i, ev.Seq)
			}
			if ev.DeviceKey != "h:22" || ev.Type != "attempt_failed" {
				t.Errorf("信封字段不符: %+v", ev)
			}
		}
	}
}

// ADR-0009:慢消费者只丢自己的——满队列订阅者不阻塞发布方,也不影响他人。
func TestSlowConsumerOnlyDropsOwn(t *testing.T) {
	bus := New()
	slow := bus.Subscribe(2)  // 不消费,占满 2 槽后开始丢
	fast := bus.Subscribe(64) // 事后一次性收齐
	for i := 0; i < 20; i++ {
		bus.Publish("retry", "", i)
	}
	if got := collect(t, fast.C(), 20); len(got) != 20 {
		t.Fatalf("快消费者应收齐 20 条, 得 %d", len(got))
	}
	if got := collect(t, slow.C(), 2); len(got) != 2 {
		t.Fatalf("慢消费者应先收下前 2 条, 得 %d", len(got))
	}
	if d := slow.Dropped(); d != 18 {
		t.Errorf("慢消费者丢弃计数应 18, 得 %d", d)
	}
	if d := fast.Dropped(); d != 0 {
		t.Errorf("快消费者不应有丢弃, 得 %d", d)
	}
}

// 退订:队列关闭、后续发布安全(不投递、不 panic)。
func TestUnsubscribeClosesQueue(t *testing.T) {
	bus := New()
	sub := bus.Subscribe(0)
	bus.Publish("dead", "", nil) // 先缓冲一条
	sub.Unsubscribe()
	sub.Unsubscribe() // 幂等

	for range sub.C() { // 排干残余缓冲后, 循环因关闭而结束
	}
	bus.Publish("dead", "", nil) // 对已退订者不应产生任何效果
	if d := sub.Dropped(); d != 0 {
		t.Errorf("已退订者丢弃计数不应增长, 得 %d", d)
	}
}

// 并发发布:100 条并发事件,单一订阅者收到的 Seq 严格递增、总数正确。
func TestSeqStrictlyIncreasingUnderConcurrentPublish(t *testing.T) {
	bus := New()
	sub := bus.Subscribe(1000)
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				bus.Publish("heartbeat", "", nil)
			}
		}()
	}
	wg.Wait()

	got := collect(t, sub.C(), 100)
	for i := 1; i < len(got); i++ {
		if got[i].Seq != got[i-1].Seq+1 {
			t.Fatalf("并发发布下 Seq 应仍严格递增: %d 后出现 %d", got[i-1].Seq, got[i].Seq)
		}
	}
}

// 竞态综合演练(-race):发布、订阅、退订、消费同时进行,不死锁不竞态。
func TestConcurrentLifecycle(t *testing.T) {
	bus := New()
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				bus.Publish("log_appended", "", nil)
			}
		}()
	}
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				sub := bus.Subscribe(4)
				sub.Unsubscribe() // 先关闭, 再排干缓冲(发布与关闭均在 bus 锁内, 无 send-closed 竞态)
				for range sub.C() {
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("并发生命周期演练超时(疑似死锁)")
	}
}
