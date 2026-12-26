package players

import (
	"sync/atomic"

	"github.com/hwcer/cosgo/uuid"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// ============================================================================
// 玩家容器:管理器 + 单玩家取用
// ============================================================================
//
// 并发模型只有一种:每玩家一把互斥锁(Player.Lock/Unlock),业务跑在调用方(rpcx 请求)协程上,
// 同一玩家串行、不同玩家真并行。跨玩家一律走批量锁(batch.go)。
//
// manage 为 nil 表示本进程没有玩家容器（见 service.go）。
var manage *player.Manage

// newManage 创建玩家容器
func newManage() {
	manage = player.NewManage()
}

// get 只获取在线玩家。公开入口见 Get
func get(uid string, handle player.Handle) error {
	Shutdown.Occupied.Add()
	defer Shutdown.Occupied.Sub()
	if err := Available(); err != nil {
		return err
	}
	p, ok := manage.Load(uid)
	if !ok {
		return errors.ErrNotOnline
	}
	p.Lock()
	defer p.Unlock()
	//必须先判状态再 Reset:拿到锁时可能已经被 released 卸载。
	//!Loaded() 是懒加载的 Updater(批量锁 / Load(lazy=true) 建的,未整档加载,读要 Select+Data、
	//扫描报错)——它不是可当在线玩家交给业务的对象,这里必须挡住。返回 ErrNotOnline 也正好让
	//context/locker.go 与 gomcp 那两条「Get 失败→退回 Load」的降级链继续成立,由 load 转正它。
	//Updater==nil 只剩 acquire 之后、prepare 之前那一瞬(锁内),拿到锁时不会再看到,判它只是防御。
	if p.Denied(atomic.LoadInt32(&p.Status)) || p.Updater == nil || !p.Updater.Loaded() {
		return errors.ErrNotOnline
	}
	return withRequest(p, handle)
}

// withRequest 由调用方持有玩家锁。即使 Reset 失败或回调 panic 也要在解锁前 Release。
func withRequest(p *player.Player, handle player.Handle) error {
	defer p.Release()
	if err := p.Reset(); err != nil {
		return err
	}
	return handle(p)
}

// load 加载玩家并在锁内执行 handle。公开入口见 Load / Login
//
//	test        只选对象:true 用独立的测试对象(key "~uid",见 player.New),不与真实玩家共用;
//	            是否「只改内存不写库」由业务在 handle 里自己调 p.Updater.Testing(true)
//	lazy=false  整档加载(懒加载实例就地转正,已整档的不重拉)
//	lazy=true   懒加载:不预拉任何数据,读前 Select + Data(契约同批量锁,见 player.Locker)
//
// lazy 与 Player.Loading / updater.Loading 的同名参数同义。
func load(uid string, test, lazy bool, handle player.Handle) (err error) {
	Shutdown.Occupied.Add()
	defer Shutdown.Occupied.Sub()
	if err = Available(); err != nil {
		return err
	}
	return loadAdmitted(uid, test, lazy, handle)
}

// loadAdmitted 仅供已通过准入检查的请求和已登记的后台业务调用。
func loadAdmitted(uid string, test, lazy bool, handle player.Handle) error {
	r, err := acquire(uid, test, nil)
	if err != nil {
		return err
	}
	defer r.Unlock()
	if err = prepare(r, lazy); err != nil {
		return err
	}
	return withRequest(r, handle)
}

// acquire 取得 uid 的玩家锁位,返回时**已持有该玩家的锁**(调用方负责 Unlock)。
// 玩家在内存就用现成的(先判拒绝态);不在内存放入一个新对象。数据由 prepare 负责。
// Load / Login 与批量锁共用这一份,两条路「不在内存」的处理从此一致。
// lock 仅用于已在内存的玩家。单玩家传 nil 正常等锁，批量锁传可取消的取锁函数。
func acquire(uid string, test bool, lock func(*player.Player) error) (*player.Player, error) {
	//🔴 uid 合法性必须在这里挡:漏掉的后果不是报错而是**静默**——任何一个字符串都会在 Manage
	//里种下一个对象,占着内存等 daemon 回收,而调用方以为自己操作成功了
	if !uuid.IsValid(uid) {
		return nil, errors.ErrArgEmpty
	}
	key := uid
	if test {
		key = player.New(uid, true).Key()
	}
	for {
		p, ok := manage.Load(key)
		if !ok {
			fresh := player.New(uid, test)
			fresh.Lock()
			var loaded bool
			p, loaded = manage.LoadOrStore(key, fresh)
			if !loaded {
				fresh.KeepAlive(0)
				return fresh, nil
			}
			fresh.Unlock()
		}
		if lock == nil {
			p.Lock()
		} else if err := lock(p); err != nil {
			return nil, err
		}
		status := atomic.LoadInt32(&p.Status)
		if !p.Denied(status) {
			return p, nil
		}
		// 到达时已经进入 Unload，等到锁时旧实例可能已移出管理器。
		// 仅在业务尚未开始且旧实例已正常卸载时重新查找，拒绝态仍直接返回。
		released := status == player.StatusReleased && p.Updater == nil
		p.Unlock()
		if !released {
			return nil, errors.ErrNotOnline
		}
		if current, _ := manage.Load(key); current == p {
			return nil, errors.ErrNotOnline
		}
	}
}

// prepare 保证玩家有可用的 Updater(调用方持锁):lazy=true 至少懒加载(已有 Updater 的不动);
// lazy=false 整档(懒加载实例就地转正,已整档的跳过)。
//
// 失败时对象若落到拒绝态(新建 Updater 失败 / panic,见 Player.Loading)就摘出 Manage:daemon 只回收
// None/Offline/Terminated,不摘的话这个对象恒为拒绝态,该玩家要等进程重启才登录得进来。
// 懒加载实例转正失败时状态已恢复、对象仍可用(updater 退回懒加载),不摘:它可能带着
// 未提交成功的 BulkWrite 队列,摘了就丢了。
// 懒加载玩家**留在 Manage 里不删**:处理期间别人可能已经拿到同一个指针正在等锁,删掉等于让它
// 在 Manage 之外操作孤儿对象。之后登录由 Loading 转正,没人来就由 daemon 回收。
func prepare(r *player.Player, lazy bool) error {
	if r.Updater != nil && (lazy || r.Updater.Loaded()) {
		return nil
	}
	if err := r.Loading(lazy); err != nil {
		if r.Denied() {
			manage.Delete(r.Key())
		}
		return err
	}
	return nil
}
