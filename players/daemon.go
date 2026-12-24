package players

import (
	"context"
	"runtime/debug"
	"sort"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosgo/binder"
	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/cosgo/values"
	"github.com/hwcer/gateway/gwcfg"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// Connected 连线，不包括断线重连等
func Connected(p *player.Player, meta values.Metadata) (err error) {
	status := atomic.LoadInt32(&p.Status)
	//拒绝态一律不许上线。下面的 else 本来也会挡住,这里显式判一次,新增拒绝态时不会漏
	if p.Denied(status) {
		return errors.ErrLoginWaiting
	}

	gateway := uint64(meta.GetInt64(gwcfg.ServiceMetadataGateway))
	if gateway == 0 {
		return errors.New("gateway is empty")
	}

	//会话截止(实名防沉迷)到点后拒绝一切激活:在线的由 worker 的 deadlineKick 踢,
	//掉线宽限期内试图重连/复活的在这里拦——不拦的话断线玩家可以踩着截止时刻复活
	if d := p.Deadline(); d > 0 && times.Now().Unix() >= d {
		return errors.ErrLoginWaiting
	}

	//上线前先确保数据就绪。Connected 只管"算不算在线",数据一向由 Loading 负责;
	//正常登录路径(Login = Load(lazy=false) + Connected)早已加载过,Loading 幂等、零成本。
	//这里兜的是懒加载对象(批量锁 / Load(lazy=true) 建的)被直接激活的情况——没有这一步就会出现
	//"在线却没有整档数据"的玩家:它在在线数里占一个、Send 也会尝试发包,却要等第一个业务
	//请求经「Get 失败 → 退回 Load(lazy=false)」降级链才转正。
	//放在 gateway 校验之后:那是纯内存判断,不该为一个注定失败的上线去读一次库。
	if e := p.Loading(false); e != nil {
		logger.Debug("player loading failed on connected:%v,%v", p.Uid(), e)
		return errors.ErrLoginWaiting
	}

	defer func() {
		if err == nil {
			p.KeepAlive(0)
			p.Login = p.Unix()
		}
	}()

	if ip := meta.GetString(gwcfg.ServiceMetadataAddress); ip != "" {
		p.Address = ip
	}

	oldGateway := p.Gateway
	p.Gateway = gateway
	if b := binder.GetBinder(meta, binder.HeaderAccept, binder.HeaderContentType); b != nil {
		p.Binder = b
	}
	// 不同端不同协议顶号
	if status == player.StatusConnected {
		if oldGateway == gateway {
			Emit(p, EventReconnect)
		} else {
			Emit(p, EventReplace)
		}
		return
	} else if status == player.StatusNone || status == player.StatusDisconnect || status == player.StatusOffline {
		if !atomic.CompareAndSwapInt32(&p.Status, status, player.StatusConnected) {
			return errors.ErrLoginWaiting
		}
	} else {
		return errors.ErrLoginWaiting
	}

	if p.Message == nil {
		p.Message = &player.Message{}
	}
	playersOnline.Add(1)
	Emit(p, EventConnect)
	return
}

// deadlineKick 会话截止到点强制下线锁内执行体（实名防沉迷）。
// 与 disconnect 的差别:不等心跳超时、不给断线重连留宽限——Terminate 置拒绝态后
// 发 EventDeadline 交业务收尾(断开网关连接、落"下次可登录时间"一类的档案都在
// 那里做,框架不掺网关动作)。Terminated 之后的释放走 daemon 既有的 released
// 通道(不等超时)。
func deadlineKick(p *player.Player) {
	if !Terminate(p) {
		return
	}
	Emit(p, EventDeadline)
}

// disconnect 锁内执行体（worker 任务包与 shutdown runLocked 共用，见 migrate.go）。
func disconnect(p *player.Player) {
	status := atomic.LoadInt32(&p.Status)
	if status != player.StatusConnected {
		return
	}
	if !atomic.CompareAndSwapInt32(&p.Status, player.StatusConnected, player.StatusDisconnect) {
		return
	}
	p.KeepAlive(0)
	playersOnline.Add(-1)
	Emit(p, EventDisconnect)
}

// offline 锁内执行体（worker 任务包与 shutdown runLocked 共用，见 migrate.go）。
func offline(p *player.Player) {
	status := atomic.LoadInt32(&p.Status)
	if status != player.StatusDisconnect {
		return
	}
	if !atomic.CompareAndSwapInt32(&p.Status, status, player.StatusOffline) {
		return
	}
	p.KeepAlive(0)
	Emit(p, EventOffline)
}

// recycling 进入回收站，StatusNone 直接转为 StatusOffline 不触发事件
func recycling(p *player.Player) {
	status := atomic.LoadInt32(&p.Status)
	if status == player.StatusNone {
		if !atomic.CompareAndSwapInt32(&p.Status, status, player.StatusOffline) {
			return
		}
	}
	key := p.Key()
	if _, ok := playersRecycling[key]; !ok {
		playersRecycling[key] = p
		logger.Debug("Players.Recycling uid:%v", p.Uid())
	}
}

// released 锁内执行体（worker 任务包/releaseAll 用；成败经 Status==Released 判定）。
// manage.Delete 在锁内直接做:
// 全库不存在「持管理器锁等玩家锁」的路径（见 migrateTask 注释）,同向安全。
func released(p *player.Player) {
	if err := releasedErr(p); err != nil {
		logger.Alert("Players.release uid:%v,err:%v", p.Uid(), err)
	}
}

// releasedErr released 的主体:卸载并移出管理器,失败回传原因(状态已还原);
// 状态不允许释放的回 nil——那不是写失败,调用方按状态归类。
func releasedErr(p *player.Player) error {
	status := atomic.LoadInt32(&p.Status)
	if status != player.StatusOffline && status != player.StatusTerminated {
		return nil
	}
	if !atomic.CompareAndSwapInt32(&p.Status, status, player.StatusReleased) {
		return nil
	}
	//Released 是卸载期间的拒绝态。Reset 或 Unload 抛出 panic 也必须还原，
	//否则执行池 recover 后会把仍在管理器里的对象误报为释放成功。
	defer func() {
		if e := recover(); e != nil {
			atomic.StoreInt32(&p.Status, status)
			panic(e)
		}
	}()
	err := p.Reset()
	if err == nil {
		err = p.Unload()
	}
	if err != nil {
		atomic.StoreInt32(&p.Status, status) //还原成进来时的状态,Terminated 不能退化成 Offline 被复活
		p.Release()
		return err
	}
	manage.Delete(p.Key())
	return nil
}

func worker() {
	//覆盖已经开始的扫描和投递。Stopping 后不再启动下一轮扫描。
	Shutdown.occupied.Add(1)
	defer Shutdown.occupied.Add(-1)
	if !phase.Available() {
		return
	}
	defer func() {
		if e := recover(); e != nil {
			logger.Debug("Players worker error:%v \n %v", e, string(debug.Stack()))
		}
	}()
	if playersRecycling == nil {
		playersRecycling = map[string]*player.Player{}
	}
	now := times.Now().Unix()
	connectedTime := now - Options.ConnectedTime
	disconnectTime := now - Options.DisconnectTime
	offlineTime := now - Options.OfflineTime

	//扫描阶段只做状态判定并收集,不在 Range 内做状态迁移:
	//Range 持有 Manage 读锁,而 disconnect/offline 要抢玩家锁并触发业务事件(可能再抢其他全局锁),
	//持全局读锁等细粒度锁会把登录路径(Manage 写锁)整体挡住,批量掉线时形成全局停顿
	//同一玩家同一 tick 可能判定出多个动作(状态迁移 + 异步事件),收拢成一个任务包
	//(见 migrateTask)——分头投递会反复抢玩家锁
	var tot int32
	var recy []*player.Player
	tasks := map[*player.Player]*migrateTask{}
	add := func(p *player.Player, h migrateFunc) {
		t := tasks[p]
		if t == nil {
			t = &migrateTask{p: p}
			tasks[p] = t
		}
		t.handles = append(t.handles, h)
	}
	manage.Range(func(_ string, p *player.Player) bool {
		tot += 1
		//会话截止(实名防沉迷)优先于一切常规状态迁移:在线与掉线宽限期内的到点即踢,
		//不给断线玩家留"踩着截止时刻重连复活"的窗口。Denied(已踢/已释放)不再投递;
		//Offline 之后本就只剩"重新登录"一条复活路,由 Connected 入口的同款检查拦
		if d := p.Deadline(); d > 0 && now >= d && !p.Denied() {
			add(p, deadlineKick)
			return true
		}
		switch atomic.LoadInt32(&p.Status) {
		case player.StatusNone, player.StatusOffline:
			if p.Heartbeat() < offlineTime {
				recy = append(recy, p)
			}
		case player.StatusConnected:
			if p.Heartbeat() <= connectedTime {
				add(p, disconnect)
			}
		case player.StatusDisconnect:
			if p.Heartbeat() < disconnectTime {
				add(p, offline)
			}
		case player.StatusTerminated:
			add(p, released) //踢下线不等超时
		default:
		}
		//异步事件同样只收集(Pending 是无锁原子读),并入同一任务包锁内统一执行
		//(闭包适配 migrateFunc 形态,处理入口 Inbox.Trigger 见 players/inbox)
		if p.Inbox != nil && p.Inbox.Pending() {
			add(p, func(p *player.Player) {
				if p.Inbox != nil {
					p.Inbox.Trigger()
				}
			})
		}
		return true
	})
	playersMemory.Store(tot)

	//以下均已脱离 Manage 读锁。🔴 **迁移动作一律投给执行池**(见 migrate.go):它们都要抢玩家锁,
	//而 released 还会在锁内做一次 BulkWrite —— 留在 daemon 里串行跑的话,扫描周期就由最慢的
	//那个玩家决定。daemon 到这里只剩"谁该迁移到哪个状态"这一件事。
	for _, t := range tasks {
		migratePost(t) //投满即丢:丢掉不丢状态,下个 tick 重新收集到
	}

	//recycling 例外:它只往 playersRecycling 这张 daemon 私有的表里记一笔,不抢任何玩家锁、
	//也不碰 Updater。投出去反而要给那张表加锁,留在本协程里最省事。
	for _, p := range recy {
		recycling(p)
	}
	//回收站清理:只有内存压力超过阈值才动手,平时离线玩家就留在缓存里等重连
	ct := tot
	if len(playersRecycling) == 0 || tot < Options.MemoryPlayer+Options.MemoryRelease {
		return
	}
	var dict []*player.Player
	for _, p := range playersRecycling {
		dict = append(dict, p)
	}
	sort.Slice(dict, func(i, j int) bool {
		return dict[i].Heartbeat() < dict[j].Heartbeat()
	})

	//一个 tick 释放一批(ReleaseBatch 个)。释放已经不在 daemon 协程里跑了,分批的理由
	//换成了另外两条:一次退潮把上千个玩家的落库同时压给数据库不是好主意,执行池的队列也吃不下。
	//这一批没轮到的留在回收站,下个 tick 继续。
	var freed int32
	next := map[string]*player.Player{}
	for _, p := range dict {
		if ct > Options.MemoryPlayer && freed < Options.ReleaseBatch {
			//🔴 投出去就从回收站摘掉,**不等结果**:释放失败(Unload 报错)时 released 会把状态
			//还原成 Offline,下一个 tick 的扫描会把他重新收进回收站 —— 自愈,不必在这里等。
			if migratePost(&migrateTask{p: p, handles: []migrateFunc{released}}) {
				ct--
				freed++
				continue
			}
		}
		if atomic.LoadInt32(&p.Status) == player.StatusOffline {
			next[p.Key()] = p
		}
	}
	playersRecycling = next
	if freed >= Options.ReleaseBatch && ct > Options.MemoryPlayer {
		logger.Trace("Players.release 本批已放满 %d 个,剩余 %d 待清理", freed, ct-Options.MemoryPlayer)
	}
}

func daemon(ctx context.Context) {
	migrateStart() //状态迁移执行池,daemon 自己只扫描收集
	t := time.Second * time.Duration(Options.Heartbeat)
	timer := time.NewTimer(t)
	defer timer.Stop()
	defer sweep()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			//扣除 worker 自身耗时,让扫描周期稳定在 t,而不是 t+worker 耗时;
			//worker 超时也不 back-to-back 连跑,留一个调度间隙
			start := times.Now()
			worker()
			if d := t - times.Now().Sub(start); d > 0 {
				timer.Reset(d)
			} else {
				timer.Reset(time.Millisecond)
			}
		}
	}
}

// sweep daemon 退出时的收尾(2026-12-22 F3 起两分支):
//
//	正常路径  EventTypStopping 已在 scc.Cancel 之前跑完首轮保存(report != nil)
//	          ——这里只做增量残扫:等执行池排空后,把首轮保存之后才变可释放的尾巴
//	          (在途超时的、Loading 转正、执行池遗留)再放一遍,逐玩家 CAS 幂等。
//	防御路径  停服事件未触发(未到 Started 即退出等):这里发起首轮保存并等它结束。
//
// 两条路径上没能释放的对象都进重试循环(不设时限,见 retry);首轮保存已因强制
// 收尾的不再起轮。残扫在进度流关闭之后,只打日志。
func sweep() {
	//两条路径都先排空执行池，否则早期退出时最后一轮投递可能无人消费。
	migrateWait()
	migrateDrain()
	Shutdown.Flush() //防御路径:停服事件没触发时由这里发起;已发起过则什么都不做
	//等本轮保存结束(可能就是上一行刚发起的)。Reset 在 Stopping 之后不可能发生,
	//这里读到的必是本轮的通道对;拿到已结束的旧轮则立即通过
	if rd := Shutdown.current.Load(); rd != nil {
		<-rd.done
	}
	if e := Shutdown.final.Load(); e != nil && e.State == RetryForced {
		return
	}
	if r := Shutdown.report.Load(); r != nil && r.Occupied > 0 {
		//首次超时的请求此时已收到取消信号。等归还后再取快照，避免遗漏排队期间新建的对象。
		//强制收尾:不再等在途归还,能释放的先放一轮(还持着锁的记为未释放)。
		Shutdown.waitInflight()
	}
	rel := collect()
	if len(rel) == 0 {
		return
	}
	//并行释放并等齐:每个脏玩家一次 BulkWrite,串行跑的话停服时间 = 玩家数 × 一次 DB 往返。
	//不能借用执行池 —— 此刻 scc 的 ctx 已经 Done,池里的 worker 正在退出,见 releaseAll。
	res := releaseAll(rel, false)
	if res.failed > 0 && retryable() {
		res = Shutdown.retry(res, nil)
	}
	if res.failed > 0 && !res.forced {
		logger.Alert("停服增量残扫:剩余 %d 个对象仍未释放", res.failed)
	}
}
