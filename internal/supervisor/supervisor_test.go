package supervisor

import (
	"errors"
	"slices"
	"testing"
)

// 顺序启动;失败逆序回滚;StopAll 逆序关停。
func TestStartStopOrderAndRollback(t *testing.T) {
	var log []string
	mk := func(name string, fail bool) Component {
		return Component{
			Name: name,
			Start: func() error {
				if fail {
					return errors.New(name + " 启动失败")
				}
				log = append(log, "start:"+name)
				return nil
			},
			Stop: func() error {
				log = append(log, "stop:"+name)
				return nil
			},
		}
	}

	// 正常路径:start a,b,c → stop c,b,a
	s := New()
	s.Register(mk("a", false))
	s.Register(mk("b", false))
	s.Register(mk("c", false))
	if err := s.StartAll(); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	if err := s.StopAll(); err != nil {
		t.Fatalf("StopAll: %v", err)
	}
	want := []string{"start:a", "start:b", "start:c", "stop:c", "stop:b", "stop:a"}
	if !slices.Equal(log, want) {
		t.Errorf("顺序不符:\n got  %v\n want %v", log, want)
	}

	// 失败回滚:c 失败 → a,b 逆序回滚,错误可见
	log = nil
	s2 := New()
	s2.Register(mk("a", false))
	s2.Register(mk("b", false))
	s2.Register(mk("c", true))
	if err := s2.StartAll(); err == nil {
		t.Fatal("c 失败应返回错误")
	}
	want2 := []string{"start:a", "start:b", "stop:b", "stop:a"}
	if !slices.Equal(log, want2) {
		t.Errorf("回滚顺序不符:\n got  %v\n want %v", log, want2)
	}
	if st := s2.Status()["c"]; st != "error:c 启动失败" {
		t.Errorf("失败组件状态应 error:<msg>, 得 %q", st)
	}
}

// Stop 错误不阻断后续关停,但记入状态并返回首个错误。
func TestStopAllTolerant(t *testing.T) {
	s := New()
	s.Register(Component{
		Name:  "bad",
		Start: func() error { return nil },
		Stop:  func() error { return errors.New("关停失败") },
	})
	s.Register(Component{
		Name:  "good",
		Start: func() error { return nil },
		Stop:  func() error { return nil },
	})
	if err := s.StartAll(); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	err := s.StopAll()
	if err == nil {
		t.Fatal("应返回首个关停错误")
	}
	st := s.Status()
	if st["bad"] != "error:关停失败" || st["good"] != "stopped" {
		t.Errorf("状态不符: %v", st)
	}
}
