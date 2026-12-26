package players

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosgo/binder"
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

	//会话截止(实名防沉迷)到点后拒绝一切激活:在线的由心跳任务的 deadlineKick 踢,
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
	if p.Error != nil {
		return p.Error
	}

	defer func() {
		if err == nil {
			p.ReleaseTimes.Store(0)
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
	switch status {
	case player.StatusConnected:
		if oldGateway == gateway {
			Emit(p, EventReconnect)
		} else {
			Emit(p, EventReplace)
		}
		return p.Error
	case player.StatusNone, player.StatusDisconnect, player.StatusOffline:
		if !atomic.CompareAndSwapInt32(&p.Status, status, player.StatusConnected) {
			return errors.ErrLoginWaiting
		}
	default:
		return errors.ErrLoginWaiting
	}

	if p.Message == nil {
		p.Message = &player.Message{}
	}
	playersOnline.Add(1)
	Emit(p, EventConnect)
	return p.Error
}

// deadlineKick 会话截止到点强制下线锁内执行体（实名防沉迷）。
// 与 disconnect 的差别:不等心跳超时、不给断线重连留宽限——Terminate 置拒绝态后
// 发 EventDeadline 交业务收尾(断开网关连接、落"下次可登录时间"一类的档案都在
// 那里做,框架不掺网关动作)。Terminated 之后的释放走 daemon 既有的 released
// 通道(不等超时)。
func deadlineKick(p *player.Player) error {
	if !Terminate(p) {
		return nil
	}
	Emit(p, EventDeadline)
	return nil
}

func flushInbox(p *player.Player) error {
	p.Inbox.Flush()
	return nil
}

// heartbeatAction 扫描时筛选任务，执行时在玩家锁内重新检查心跳和会话截止时间。
func heartbeatAction(p *player.Player, status int32, now int64) player.Handle {
	if d := p.Deadline(); d > 0 && now >= d && !p.Denied(status) {
		return deadlineKick
	}
	switch status {
	case player.StatusConnected:
		if p.Heartbeat() <= now-Options.ConnectedTime {
			return disconnect
		}
	case player.StatusDisconnect:
		if p.Heartbeat() < now-Options.DisconnectTime {
			return offline
		}
	}
	return nil
}

// 持锁后独立复查回收和普通工作。回收让路时仍执行有效工作，全部失效才跳过 Reset。
func checkScan(task *background) error {
	p := task.p
	if task.finish != nil {
		if err := checkRecycle(p); err != errTaskExpired {
			return err
		}
		task.finish = nil
	}
	status := atomic.LoadInt32(&p.Status)
	if p.Denied(status) {
		return errTaskExpired
	}
	due := heartbeatAction(p, status, times.Now().Unix()) != nil
	task.works = scanHandles(p, due, false)
	if len(task.works) == 0 {
		return errTaskExpired
	}
	return nil
}

func heartbeat(p *player.Player) error {
	if action := heartbeatAction(p, atomic.LoadInt32(&p.Status), p.Unix()); action != nil {
		return action(p)
	}
	return nil
}

// disconnect 由心跳和停服流程在玩家锁内调用。
func disconnect(p *player.Player) error {
	status := atomic.LoadInt32(&p.Status)
	if status != player.StatusConnected {
		return nil
	}
	if !atomic.CompareAndSwapInt32(&p.Status, player.StatusConnected, player.StatusDisconnect) {
		return nil
	}
	p.KeepAlive(0)
	playersOnline.Add(-1)
	Emit(p, EventDisconnect)
	return nil
}

// offline 由心跳和停服流程在玩家锁内调用。
func offline(p *player.Player) error {
	status := atomic.LoadInt32(&p.Status)
	if status != player.StatusDisconnect {
		return nil
	}
	if !atomic.CompareAndSwapInt32(&p.Status, status, player.StatusOffline) {
		return nil
	}
	p.KeepAlive(0)
	Emit(p, EventOffline)
	return nil
}

func checkRecycle(p *player.Player) error {
	status := atomic.LoadInt32(&p.Status)
	switch status {
	case player.StatusTerminated:
		return nil
	case player.StatusNone, player.StatusOffline:
		if backgrounds.busy(p.Key()) {
			return errTaskExpired
		}
	default:
		return errTaskExpired
	}
	now := times.Now().Unix()
	if heartbeatAction(p, status, now) != nil {
		return errTaskExpired
	}
	if p.ReleaseTimes.Load() == 0 && p.Heartbeat() >= now-Options.OfflineTime {
		return errTaskExpired
	}
	// 持锁复查通过后，从未上线的玩家直接转为离线，不触发掉线和离线事件。
	if status == player.StatusNone && !atomic.CompareAndSwapInt32(&p.Status, player.StatusNone, player.StatusOffline) {
		return errTaskExpired
	}
	return nil
}

// released 在后台请求完成 Release 后、归还玩家锁前执行。
func released(p *player.Player) error {
	pending := p.Inbox.Pending()
	attempt := int(p.ReleaseTimes.Load()) + 1
	if pending {
		limit := Options.ReleaseLimit
		if limit <= 0 {
			limit = defaultReleaseLimit
		}
		// ReleaseTimes 只含此前的失败，本轮达到上限时不再因新事件推迟卸载。
		if attempt < limit {
			return ErrInboxPending
		}
	}

	// 在业务完成后才标记 Released。失败时保留下线结果，避免重试重复触发。
	status := atomic.LoadInt32(&p.Status)
	if status == player.StatusReleased {
		if p.Updater != nil {
			return fmt.Errorf("%w: Released 玩家仍持有 Updater", ErrNotReleasable)
		}
		return nil
	}
	if (status != player.StatusOffline && status != player.StatusTerminated) ||
		!atomic.CompareAndSwapInt32(&p.Status, status, player.StatusReleased) {
		return fmt.Errorf("%w: status=%s", ErrNotReleasable, player.StatusName(status))
	}
	defer func() {
		if e := recover(); e != nil {
			atomic.StoreInt32(&p.Status, status)
			panic(e)
		}
	}()
	if err := p.Unload(); err != nil {
		atomic.StoreInt32(&p.Status, status)
		return err
	}
	manage.Delete(p.Key())
	if pending {
		logger.Alert("玩家达到释放上限，已丢弃本轮新增的待处理事件 uid=%s attempts=%d", p.Uid(), attempt)
	}
	return nil
}

func daemon(ctx context.Context) {
	defer backgrounds.stop()
	t := time.Second * time.Duration(Options.Heartbeat)
	timer := time.NewTimer(t)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			// 扣除本轮扫描耗时，超时后仍保留一次调度间隙。
			start := times.Now()
			Recycling.scan()
			if d := t - times.Now().Sub(start); d > 0 {
				timer.Reset(d)
			} else {
				timer.Reset(time.Millisecond)
			}
		}
	}
}
