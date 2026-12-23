package yyds

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hwcer/cosgo"
	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/options"
	"github.com/hwcer/yyds/players"
	"github.com/hwcer/yyds/players/player"
)

type pendingBulk struct{ updater.BulkWrite }

func (pendingBulk) Submit() error { return context.DeadlineExceeded }

func TestShutdownState(t *testing.T) {
	for _, tc := range []struct {
		report        players.ShutdownReport
		notify        string
		state, reason string
	}{
		{players.ShutdownReport{}, "skip", "ok", ""},
		{players.ShutdownReport{Unresolved: 2, ResidualQueues: 1}, "ok", "fail", "write-failed"},
		{players.ShutdownReport{ResidualQueues: 1}, "ok", "timeout", ""},
		{players.ShutdownReport{Remaining: 2, Locked: 1}, "ok", "timeout", ""},
		{players.ShutdownReport{Occupied: 1}, "ok", "timeout", ""},
		{players.ShutdownReport{}, "fail", "fail", "error"},
		{players.ShutdownReport{Unresolved: -1}, "ok", "fail", "error"},
	} {
		state, reason := shutdownState(tc.report, tc.notify, true)
		if state != tc.state || reason != tc.reason {
			t.Errorf("退出判定 %+v 得到 %q %q", tc, state, reason)
		}
	}
	for _, id := range []string{"", "a b", "a\nb", "a=b", "中文"} {
		if validID(id) {
			t.Errorf("不应允许标识 %q", id)
		}
	}
	if err := (&Module{ShutdownCheck: &ShutdownCheck{}}).Init(); err == nil {
		t.Fatal("缺少采样与输出回调时不能启用自检")
	}
}

// 子进程运行完整生命周期，避免全局事件、协程、日志和一次性保存报告影响其他用例。
func TestShutdownCheck(t *testing.T) {
	mode := os.Getenv("YYDS_TEST_SHUTDOWN")
	if mode == "" {
		for _, m := range []string{"ok", "write", "retry", "notify", "invalid", "panic"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestShutdownCheck$", "-test.timeout=15s")
			cmd.Env = append(os.Environ(), "YYDS_TEST_SHUTDOWN="+m)
			cmd.Dir = t.TempDir()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s 退出自检失败 %v\n%s", m, err, out)
			}
		}
		return
	}
	os.Args = os.Args[:1]
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if mode == "notify" && req.URL.Path == "/test/server/close" {
			fmt.Fprint(w, `{"code":5,"data":"rejected"}`)
			return
		}
		fmt.Fprint(w, `{"code":0}`)
	}))
	defer master.Close()
	cosgo.Config.Set("appid", "test")
	cosgo.Config.Set("master", master.URL)
	cosgo.Config.Set("verify", 0)
	cosgo.Config.Set("game.sid", 11)
	cosgo.Config.Set("game.local", "127.0.0.1")
	options.Setting.GetRole = func(*updater.Updater) options.Role { return nil }
	players.Options.FlushTimeout = 5 * time.Millisecond
	var lines []string
	m := New()
	m.ShutdownCheck = &ShutdownCheck{
		Identity: func() (string, string) {
			if mode == "invalid" {
				return "job\nextra=1", "p11"
			}
			return "job-2", "p11"
		},
		Unresolved: func() int64 {
			// finish 前移:采样发生在 Stopped 推进之前,合法状态是 Stopping(全流程已尽)
			if phase.Get() < phase.Stopping {
				t.Error("采样过早")
			}
			if mode == "panic" {
				panic("采样失败")
			}
			if mode == "write" {
				return 2
			}
			return 0
		},
		Warn: func(item, state string, kv ...any) {
			line := item + " " + state
			for i := 0; i < len(kv); i += 2 {
				if kv[i] == "ms" {
					kv[i+1] = 0
				}
				line += fmt.Sprintf(" %v=%v", kv[i], kv[i+1])
			}
			lines = append(lines, line)
		},
	}
	cosgo.Start(false, m)
	if mode == "retry" {
		domain := updater.New()
		domain.Config.BulkWrite = func(*updater.Updater) updater.BulkWrite { return pendingBulk{} }
		u := domain.New(player.New("test", false))
		u.BulkWrite()
		if err := u.Unload(); err == nil {
			t.Fatal("模拟超时未保留队列")
		}
	}
	if len(lines) != 0 || !players.Shutdown.Go(func(ctx context.Context) {
		<-ctx.Done()
	}) {
		t.Fatal("启动未完成或提前输出")
	}
	cosgo.Close()
	cosgo.Close()
	want := "shutdown-step ok system=framework ms=0 sid=11 notify=ok deploy=job-2 process=p11 failed=0 unknown=0 left=0 locked=0 occupied=0 first_left=0 first_locked=0 first_occupied=1"
	if mode == "retry" {
		want = strings.Replace(want, "step ok", "step timeout", 1)
		want = strings.Replace(want, "failed=0 unknown=0", "failed=0 unknown=1", 1)
	} else if mode != "ok" {
		want = strings.Replace(want, "step ok", "step fail", 1)
	}
	switch mode {
	case "write":
		want = strings.Replace(want, "failed=0", "failed=2", 1) + " reason=write-failed"
	case "notify":
		want = strings.Replace(want, "notify=ok", "notify=fail", 1) + " reason=error"
	case "invalid":
		want = strings.Replace(want, " deploy=job-2 process=p11", "", 1) + " reason=error"
	case "panic":
		want, _, _ = strings.Cut(want, " failed=")
		want += " reason=error"
	}
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("预期 %q，实际 %q", want, lines)
	}
}
