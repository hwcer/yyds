package inbox

import (
	"testing"
	"time"

	"github.com/hwcer/updater"
)

// 测试用业务系统事件（-200 业务自定义段，避开框架 -100 保留段）。
const (
	testEventA updater.EventType = -iota - 200
	testEventB
)

type testEntity struct{ id string }

func (e *testEntity) Id() string { return e.id }

// newInbox 裸 Updater + 固定时刻 Reset：now 零值的 Unix() 是公元元年的负数，
// 会让 CD 门闸（u.Unix() < nexts）恒真误闸——生产路径 Reset 必先于一切，测试同构。
func newInbox(id string) (*updater.Updater, *Inbox) {
	u := updater.Default.New(&testEntity{id: id})
	u.Reset(time.Unix(1000, 0))
	var a Inbox
	a.Init(u)
	return u, &a
}

// registerOn 白盒注册监听，用例结束自清理。
func registerOn(t *testing.T, id updater.EventType, hs ...Func) {
	t.Helper()
	old, exists := handles[id]
	for _, h := range hs {
		handles[id] = append(handles[id], listener{fn: h, idx: int32(len(handles[id]))})
	}
	t.Cleanup(func() {
		if exists {
			handles[id] = old
		} else {
			delete(handles, id)
		}
	})
}

func TestInboxInitAndClear(t *testing.T) {
	var calls []*updater.Updater
	registerOn(t, testEventA, func(u *updater.Updater, _ ...int64) int64 {
		calls = append(calls, u)
		return u.Unix() + 3600
	})
	u := updater.Default.New(&testEntity{id: "first"})
	var a Inbox
	a.Init(u)
	u.Reset(time.Unix(1000, 0))
	a.Emit(testEventA, nil)
	a.Flush()
	a.Emit(testEventA, nil)
	if len(calls) != 1 || calls[0] != u || !a.Pending() || len(a.nexts) != 1 {
		t.Fatal("信箱应使用初始化时的 Updater 派发事件并记录冷却时间")
	}
	a.Clear()
	a.Flush()
	if len(calls) != 1 || a.Pending() || a.events != nil || a.nexts != nil || a.u != nil {
		t.Fatal("Clear 应清空队列、冷却时间、待处理标记和 Updater 引用")
	}
	second := updater.Default.New(&testEntity{id: "second"})
	second.Reset(time.Unix(1000, 0))
	a.Init(second)
	a.Emit(testEventA, nil)
	a.Flush()
	if len(calls) != 2 || calls[1] != second || a.Pending() {
		t.Fatal("重新初始化后应使用新的 Updater，且不受旧冷却时间影响")
	}
}

func TestInboxPendingConcurrent(t *testing.T) {
	registerOn(t, testEventA, func(*updater.Updater, ...int64) int64 { return 0 })
	u, a := newInbox("scan")
	// 模拟 daemon 在玩家锁外扫描，只有玩家协程会修改队列和 Updater。
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			a.Pending()
		}
	}()
	for range 100 {
		a.Emit(testEventA, nil)
		a.Flush()
		a.Emit(testEventA, nil)
		a.Clear()
		a.Init(u)
	}
	<-done
	if a.Pending() {
		t.Fatal("清空并重新初始化后不应有待处理事件")
	}
}

func TestFlushWithoutUpdater(t *testing.T) {
	registerOn(t, testEventA, func(*updater.Updater, ...int64) int64 {
		t.Fatal("没有 Updater 时不应派发")
		return 0
	})
	var a Inbox
	a.Emit(testEventA, nil)
	a.Flush()
	if !a.Pending() {
		t.Fatal("没有 Updater 时应保留待处理事件")
	}
}

// TestEmitNoListener 无监听时不分配事件队列和冷却表。
func TestEmitNoListener(t *testing.T) {
	var a Inbox
	a.Emit(testEventA, []int64{1})
	if a.events != nil || a.nexts != nil || a.Pending() {
		t.Fatal("无监听时不应入队")
	}
}

// 冷却中的监听也要先入队，派发时才判断冷却时间。
func TestEmitQueuesDuringCooldown(t *testing.T) {
	registerOn(t, testEventA, func(*updater.Updater, ...int64) int64 {
		return 5000 //远期门闸
	})
	_, a := newInbox("t2")
	a.Emit(testEventA, []int64{1})
	a.Flush()                      //执行并设门闸 5000,列表清空
	a.Emit(testEventA, []int64{2}) //闸内新事件
	if !a.Pending() {
		t.Fatal("冷却期内的事件仍应入队")
	}
	if len(a.events) != 1 {
		t.Fatalf("闸内事件应入列待 flush 裁决,实得 %d 条", len(a.events))
	}
}

// TestEmitPayload 事件载荷原样送达，派发后队列为空。
func TestEmitPayload(t *testing.T) {
	var got []int64
	registerOn(t, testEventA, func(_ *updater.Updater, vs ...int64) int64 {
		got = append([]int64(nil), vs...)
		return 0
	})
	_, a := newInbox("t3")
	a.Emit(testEventA, []int64{5, 6})
	if len(a.events) != 1 || a.events[0].t != testEventA {
		t.Fatalf("应当场入队,实得 %+v", a.events)
	}
	if !a.Pending() {
		t.Fatal("事件入队后应能被扫描发现")
	}
	a.Flush()
	if len(got) != 2 || got[0] != 5 || got[1] != 6 {
		t.Fatalf("载荷应原样送达 [5 6],实得 %v", got)
	}
	if a.Pending() {
		t.Fatal("派发后队列应为空")
	}
}

// TestGatedDropAndRefireOnNewEvent CD 门闸「闸住丢弃、新事件触发」：
// 首次投递执行并写入门闸；门闸期内的新事件照常缓存,但 flush 时对该监听丢弃；
// 时间推进到门闸后【空转不执行】——到期后必须再收到事件才触发。
func TestGatedDropAndRefireOnNewEvent(t *testing.T) {
	var runs int
	registerOn(t, testEventA, func(*updater.Updater, ...int64) int64 {
		runs++
		return 2000 // now 固定 1000：执行后门闸内
	})
	u, a := newInbox("t4")
	a.Emit(testEventA, []int64{1})
	a.Flush() // 首次投递无门闸可判：执行并写入 nexts=2000
	if runs != 1 {
		t.Fatal("首次投递应执行并写入门闸")
	}
	a.Emit(testEventA, []int64{2}) // 闸内新事件:入列
	a.Flush()                      // flush 对该监听丢弃该条,无脑清空列表
	if runs != 1 {
		t.Fatal("CD 未到不应执行")
	}
	if len(a.events) != 0 || a.nexts[Key{testEventA, 0}] != 2000 {
		t.Fatalf("闸内条目应被 flush 丢弃且门闸已写入,实得 events=%d nexts=%v", len(a.events), a.nexts)
	}
	if a.Pending() {
		t.Fatal("丢弃后队列应为空")
	}
	// 时间推进到门闸之后：无待处理记录,空转不执行（无新事件不触发）
	u.Reset(time.Unix(2000, 0))
	a.Flush()
	if runs != 1 {
		t.Fatalf("到期后无新事件不应执行,runs=%d", runs)
	}
	// 到期后再收到事件：触发
	a.Emit(testEventA, []int64{3})
	a.Flush()
	if runs != 2 {
		t.Fatalf("到期后新事件应执行,runs=%d", runs)
	}
}

// TestGatedBatchDropsTail 同批同事件多条：首条执行设新门闸后，
// 其余条目对该监听被同批新设的门闸盖住——直接丢弃（同批只跑首条，不逐窗补跑）。
func TestGatedBatchDropsTail(t *testing.T) {
	var runs int
	registerOn(t, testEventA, func(u *updater.Updater, _ ...int64) int64 {
		runs++
		return u.Unix() + 100 // 发射时刻+100：同批其余条目被盖住
	})
	u, a := newInbox("t5")
	for i := 0; i < 3; i++ {
		a.Emit(testEventA, []int64{int64(i)})
	}
	a.Flush() // now=1000：首条执行（设门 1100），其余两条丢弃
	if runs != 1 || len(a.events) != 0 {
		t.Fatalf("同批应只执行首条其余丢弃,runs=%d events=%d", runs, len(a.events))
	}
	// 时间推进：无残留记录，空转不执行
	u.Reset(time.Unix(1100, 0))
	a.Flush()
	if runs != 1 || a.Pending() {
		t.Fatalf("丢弃后无残留不应再执行,runs=%d pending=%v", runs, a.Pending())
	}
}

// TestPerListenerGate 🔴 门闸按事件×监听隔离:同事件三个监听——A 无 CD、B 短 CD、
// C 长门闸——B 闸着的窗口里 A 照常每次执行、C 的事件不丢给 A/B;各自 next 独立。
func TestPerListenerGate(t *testing.T) {
	var runA, runB, runC int
	registerOn(t, testEventA,
		func(*updater.Updater, ...int64) int64 { runA++; return 0 },
		func(*updater.Updater, ...int64) int64 { runB++; return 1050 },
		func(*updater.Updater, ...int64) int64 { runC++; return 5000 },
	)
	u, a := newInbox("t6")
	a.Emit(testEventA, []int64{1})
	a.Flush() // 首轮三个都执行:nexts 各自 0/1050/5000
	if runA != 1 || runB != 1 || runC != 1 {
		t.Fatalf("首轮三监听都应执行 A=%d B=%d C=%d", runA, runB, runC)
	}
	// 门闸内再两轮事件:A(无CD)每轮执行,B/C 被各自门闸丢弃——互不干扰
	a.Emit(testEventA, []int64{2})
	a.Flush()
	a.Emit(testEventA, []int64{3})
	a.Flush()
	if runA != 3 || runB != 1 || runC != 1 {
		t.Fatalf("A 应每轮执行,B/C 应被各自门闸丢弃: A=%d B=%d C=%d", runA, runB, runC)
	}
	if a.nexts[Key{testEventA, 1}] != 1050 || a.nexts[Key{testEventA, 2}] != 5000 {
		t.Fatalf("各监听 next 应独立,实得 %+v", a.nexts)
	}
	// B 门闸到期(1050),C 仍在闸内:新事件只带 B 不带 C
	u.Reset(time.Unix(1050, 0))
	a.Emit(testEventA, []int64{4})
	a.Flush()
	if runA != 4 || runB != 2 || runC != 1 {
		t.Fatalf("B 到期应触发,C 应仍被闸: A=%d B=%d C=%d", runA, runB, runC)
	}
}

// TestPanicIsolation 单监听 panic 不影响其余监听，且按无 CD 处理。
func TestPanicIsolation(t *testing.T) {
	called := false
	registerOn(t, testEventA,
		func(*updater.Updater, ...int64) int64 { panic("boom") },
		func(*updater.Updater, ...int64) int64 { called = true; return 0 },
	)
	_, a := newInbox("t7")
	a.Emit(testEventA, []int64{1})
	a.Flush() // 不应向上抛 panic
	if !called {
		t.Fatal("panic 的监听不应影响其余监听执行")
	}
	if at := a.nexts[Key{testEventA, 0}]; at != 0 {
		t.Fatalf("panic 应按无 CD 处理,实得 %d", at)
	}
}

// TestNestedChain 嵌套链：监听里再缓存的新事件（生产经 players.Emit→Inbox.Emit）
// 留到下一轮处理。
func TestNestedChain(t *testing.T) {
	var order []int32
	_, self := newInbox("t8")
	registerOn(t, testEventA, func(*updater.Updater, ...int64) int64 {
		order = append(order, 1)
		self.Emit(testEventB, []int64{9}) // 嵌套：生产中经 players.Emit 发射后缓存于此
		return 0
	})
	registerOn(t, testEventB, func(*updater.Updater, ...int64) int64 {
		order = append(order, 2)
		return 0
	})
	self.Emit(testEventA, []int64{1})
	self.Flush()
	if len(order) != 1 || order[0] != 1 {
		t.Fatalf("首轮只应执行 A,实得 %v", order)
	}
	if len(self.events) != 1 || self.events[0].t != testEventB || !self.Pending() {
		t.Fatalf("嵌套事件 B 应已入队,实得 %+v", self.events)
	}
	self.Flush()
	if len(order) != 2 || order[1] != 2 {
		t.Fatalf("下轮应执行嵌套事件 B,实得 %v", order)
	}
	if self.Pending() {
		t.Fatal("嵌套事件派发完毕后应复位待处理标记")
	}
}

// Flush 只派发事件，使用调用方给定的请求时间。
func TestFlushUsesCurrentRequest(t *testing.T) {
	var runs int
	registerOn(t, testEventA, func(*updater.Updater, ...int64) int64 {
		runs++
		return 0
	})
	u, a := newInbox("t9")
	a.Emit(testEventA, []int64{1})
	a.Flush()
	if runs != 1 || a.Pending() {
		t.Fatalf("应派发并清空队列,runs=%d pending=%v", runs, a.Pending())
	}
	// 门闸监听:首派设未来门闸后,闸内事件被 flush 丢弃、列表清空——再无待处理
	registerOn(t, testEventB, func(u *updater.Updater, _ ...int64) int64 {
		return u.Unix() + 300
	})
	a.Emit(testEventB, []int64{1})
	a.Flush() // B 首派设未来门闸
	a.Emit(testEventB, []int64{2})
	a.Flush() // 闸内:flush 丢弃该条并清空列表
	if a.Pending() {
		t.Fatal("闸内条目被 flush 丢弃后,不应再有待处理")
	}
	a.Flush()
	if u.Unix() != 1000 {
		t.Fatal("Flush 不应更新请求时间")
	}
}
