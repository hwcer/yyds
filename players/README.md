# Players

玩家管理模块，负责玩家的生命周期管理、并发控制和内存回收。

## 并发模式

**每玩家一把互斥锁**（`Player.Lock/Unlock`），没有第二种模式可选。

| | |
|---|---|
| 同步点 | 每玩家一把 `sync.Mutex`（`Player.Lock/Unlock`） |
| 并发度 | 真并发，吃满多核；业务跑在调用方（rpcx 的请求）协程上 |
| 取得一个玩家 | 拿他那把锁 |
| 取得权限之后能改谁 | **只能改锁住的那几个** |
| 跨玩家操作 | `context.Mutex().Lock/Async` 在调用方协程成批取锁，全服通过容量为 1 的 channel 串行执行，防止 ABBA |

锁就直接内嵌在 `Player` 上（`Player.mutex`），没有中间抽象层 —— 曾经有过一个
`player.Syncer` 接口和一个 `players/locker` 子包用来切换并发实现，随 actor 一起移除了。
要换并发模型的话，入口是 `Player.Lock/Unlock` 加上 `manage.go` / `batch.go` 这两个文件。

## 为什么没有 actor 模式

框架里曾经有过 `AsyncModelActor`，**已整体移除**。加回来之前先读完这一节，
否则会重走一遍已经走过两次的弯路。

### 它返工过两次，两次都是模型错误

1. **每玩家一条 chan + 一个 worker，业务在 worker 里跑**。两个实测可复现的永久性故障：
   `Lock()` 把 `holding` 通道写在共享字段上，后来者覆盖先来者（8 个协程同时"持有"同一玩家，
   随后 `close of closed channel`）；以及「A 的请求取 B」与「B 的请求取 A」各占着自己的
   worker 等对方，双方永久挂起、全程无超时。
2. **收敛成一条全局通道 + 一把全局大锁**。不死锁了，但把全服玩家操作压到**单个协程**——
   连 `Loading` 六张表、`Submit` 的 BulkWrite 都在里面跑，一次慢查询全服停顿；
   而且"排到通道 = 拥有所有玩家的操作权"这套语义与 locker **根本不能互换**；
   还长出独有故障：通道内再进通道（`context.GetPlayer` 就会），自己排在自己身后，
   必然白等一个排队超时然后失败。

### 根因：两个前提，当前装配下都不成立

**① 谁决定业务跑在哪个协程上。** rpcx 对每个请求 `go processOneRequest`
（`rpcx/server/server.go:520`，`cosrpc` 没有注入 `WorkerPool`），执行体已经定了。
actor 再把业务搬进玩家 worker，等于一个在途请求占**两个协程 + 两次调度**，是净亏。
要翻盘就得拿到 dispatch 权——而 `WorkerPool.Submit(task func())` 只给一个不透明闭包，
看不到 `req`，也就不知道该投给哪个玩家；要按 uid 路由只能在 auth 插件里偷存，
强耦合 rpcx 的内部调用顺序。

**② 框架 API 得允许异步。** `players.Get(uid, handle) error` 是同步的（原地回调、
阻塞调用方、要拿返回值）。而 actor 的排他性绑在**执行体**上：业务正跑在这个玩家的 worker 里，
"让出"只能靠从消息里 return，那等于丢掉调用栈。于是"取得别人 → 拿到结果 → 接着往下写"
这类**同步跨玩家**写法在 actor 下无解——让出锁也没用，锁本来就不是那道门。

> locker 的排他性绑在**数据**上：持有者是调用方协程，可以中途 `Unlock` 让出，调用栈不动。
> 这正是 `context.Mutex().Lock` 与 `GetPlayer` 能成立的全部原因。

### 那它还剩什么

只剩 FIFO 公平（等待者按先来后到唤醒，`sync.Mutex` 是 barging）。而这一条用
**通道令牌**就能拿到——`Lock()` 从容量 1 的通道取走令牌、`Unlock()` 放回，
Go 在 send 时把值直接交给队首等待者，后到的抢不走；零额外协程、业务栈还在请求协程里。
也就是说，per-player **worker 协程**买到的每一样东西，一把锁或一个令牌通道都给得起。

### 什么时候值得重做

三条同时满足：拿到了 dispatch 权（换传输层，或 rpcx 按 uid 路由）、框架跨玩家 API 改成异步、
并且确实需要玩家自己的事件循环（战斗循环、玩家内定时器）。缺一条就会退化成上面两次的样子。

### 请求准入

`Get`、`Load`、`Login` 和批量锁在玩家锁内检查 `Reset`。失败时返回错误，清理请求并归还锁。
批量锁中任一玩家未通过，整批跳过业务和收尾回调。跨玩家操作重新锁回自己时也检查 `Reset`，
失败后调用方应立即返回错误。异步收件箱会保留待处理事件，回收失败的玩家保留原状态，等待下一轮处理。

### 后台玩家请求

`players.Background(uid, works ...player.Handle)` 创建一批工作。持有方可以多次调用 `Handle` 追加回调，
最后调用 `Submit()` 同步执行，或调用 `Async()` 非阻塞投递。收集期间不加载玩家、不占用玩家锁，放弃整批工作无需清理。

```go
bs := players.Background(uid, settle)
bs.Handle(refresh, notify)
err := bs.Submit()
```

每个回调签名为 `func(*player.Player) error`。两种方式使用同一套加载和请求流程，
顺序为 `Lock → 按需加载 → Reset → settle → refresh → notify → Submit → Release → Unlock`。
玩家不在内存时整档加载，已有懒加载实例时就地转正。离线玩家保持离线，不触发登录事件，不增加在线人数。
框架归还提交产生的 Operator，不发客户端回包。调用 `Submit` 时不能已持有该玩家锁。

同一对象由持有方顺序使用。每批回调按追加顺序执行，独立批次之间不保证先后顺序。

- `Submit() error` 取走当前批次，在调用协程执行并返回结果。空批次返回 nil。
- `Async() bool` 成功入队返回 true，执行失败写日志。空批次、UID 无效、服务不可用或队列已满时返回 false，原批次保留，可稍后重试或同步提交。

回调返回错误、设置 `p.Error` 或发生 panic 时，框架停止后续回调，跳过提交并清理请求。已开始执行的批次不会自动重放，已产生的内存改动和外部副作用不会自动回滚。

普通业务在排队或等锁前按 UID 登记并计入 `Shutdown.Occupied`，直到请求结束。常规回收在扫描、取得玩家锁后和卸载前检查登记。有业务待执行时保留原实例。若业务到达时旧实例已开始卸载，取锁后确认其已移出管理器才重新查找。后台访问只刷新未上线和离线玩家的缓存时间，不延长在线心跳或掉线宽限期。

### 批量取得多个玩家

`context.Mutex().Lock/Async` 兼容离线操作：回调里**每个玩家都有 Updater**（已 Reset）。
玩家在内存用现成的；不在内存的以 updater **懒加载**建 Updater（`Loading(true)`，lazy 懒加载，不预拉）——
不付「整档全量加载 + 长期驻留」的代价，批量锁的典型用途（改对方一两个字段）用不上整档。

🔴 **在批量锁中读玩家数据时要假设玩家不在线**：读之前必须 `Select` + `Data`（没拉的键读到零值，
「读出来判定再写绝对值」漏了就是零值覆盖存档）；`Range` / `Len` / `All` 等扫描在懒加载下报错；
依赖 `EventTypeLoaded` 的派生状态（如物品索引）不可用。只改一两个字段、不读数据时，锁内直连 DB
（判据 `!p.Updater.Loaded()`）仍最省。完整契约见 `player.Locker` 接口上的注释。

懒加载玩家之后登录由 `Loading` 自动转正为整档在线；`players.Get` 把未转正的视为不在线（`ErrNotOnline`），
走「Get 失败 → Load」降级链完成转正。

## 玩家状态

```
StatusNone(0) → StatusConnected(2) → StatusDisconnect(3) → StatusOffline(4) → StatusReleased(5)
```

| 状态 | 值 | 说明 |
|------|---|------|
| StatusNone | 0 | 初始状态，仅被加载到内存（启动预加载或异步读取），从未上线 |
| StatusLocked | 1 | 临时锁定，Loading 期间的中间状态 |
| StatusConnected | 2 | 在线 |
| StatusDisconnect | 3 | 连接断开，等待重连 |
| StatusOffline | 4 | 掉线，进入回收队列，此时上线还能抢救 |
| StatusReleased | 5 | 正在释放资源，无法进行任何操作 |
| StatusTerminated | 6 | 被强制下线（`Terminate`），拒绝一切请求，等 daemon 释放 |

## 生命周期事件

| 事件 | 触发时机 |
|------|---------|
| EventConnect | 玩家首次上线 |
| EventReconnect | 同网关断线重连 |
| EventReplace | 不同网关顶号 |
| EventDisconnect | 心跳超时，连接断开 |
| EventOffline | 断开连接超时，业务层面掉线 |

## 回收机制

### 守护协程

随 `Start()` 启动的 `daemon` 每隔 `Heartbeat`（默认 5s）调用 `Recycling.scan()`，定时器扣除本轮扫描耗时。停服开始后不再扫描。

`Manage.Range` 在读锁内复制玩家列表，释放读锁后遍历快照。`Recycling` 根据快照计算回收额度，生成心跳、信箱和回收任务，交给 `Background` 异步调度。

分两段的原因：这些迁移要抢玩家锁并触发业务事件（可能再抢其他全局锁），在持有 `Manage` 读锁时等细粒度锁，会把需要 `Manage` 写锁的登录路径整体挡住，批量掉线时形成全局停顿。快照与投递之间状态变了不要紧——这几个函数内部都用 CAS 二次校验，会安全跳过。

### 状态流转

在线玩家需要经过完整的状态流转，每一步都有独立的超时计时：

```
Connected ──(ConnectedTime 120s 无心跳)──→ Disconnect    触发 EventDisconnect
                                              │
                                     (DisconnectTime 120s)
                                              │
                                              ↓
                                          Offline         触发 EventOffline
                                              │
                                       (OfflineTime 60s)
                                              │
                                              ↓
                                        首次回收候选       每轮扫描重新收集
                                              │
                                         (内存压力触发)
                                              │
                                              ↓
                                     Released → Unload    释放资源，从内存移除
```

断线和离线都会重置心跳时间（`KeepAlive`），下一阶段的计时从零开始。按默认配置，从最后一次心跳到满足首次回收条件，最少需要 **300 秒（5 分钟）**。

在此期间玩家随时可以重新连接，状态会跳回 `Connected`。

### 强制下线（Terminate）

`players.Terminate(p)` 把玩家迁入 `StatusTerminated`，这是**拒绝态**——`player.Denied` 会把它和 `StatusLocked` / `StatusReleased` 一起判为拒绝访问，接入层据此拒绝该玩家的一切请求，`Connected()` 也不再让他上线。欠着的 `EventDisconnect` / `EventOffline` 当场按原状态补发（`Connected` 欠两个、`Disconnect` 只欠 `Offline`、`None` / `Offline` 不欠），`Recycling` 下一轮扫描 直接 `released`，**不走 `Disconnect` / `Offline` 的宽限期**。

```text
任意可上线状态(None/Connected/Disconnect/Offline) ──Terminate──→ Terminated ──(下一个 tick)──→ Released
```

三个要点：

- **必须用状态，不能只改心跳**。接入层在任何判断之前就会 `KeepAlive` 刷新心跳，只改心跳的话玩家发一个包就把踢人无声撤销了。
- **必须覆盖所有可上线状态**，不能只踢 `Connected`。`Connected()` 允许从 `None` / `Disconnect` / `Offline` 复活，掉线但仍在内存里的玩家会顶回来。
- **调用方必须持有玩家锁**，补发事件需要访问 `Updater`。业务层操作 `c.Player` 时已持锁，踢其他玩家可通过 `Get(uid, func(p){ Terminate(p); return nil })` 执行。锁不可重入，持锁期间不要再对同一玩家调用 `Get`、`Load` 或 `Background(uid).Submit()`。

`Terminate` 只终结当前会话，释放完成后重新登录是允许的。永久封禁要靠业务侧的落库标记（如 `role.ban`）在登录路径上拦。

### StatusNone 特殊处理

`StatusNone` 是从未上线的玩家（启动预加载或异步读取到内存）。超过 `OfflineTime` 后，daemon 只将其纳入首次回收候选。回收任务取得玩家锁并复查通过后，才将其转为 `StatusOffline`，跳过掉线和离线事件。

### 内存回收策略

daemon 每轮从玩家快照中独立收集工作和回收候选。选中回收的玩家在同一批工作末尾附加卸载。`Background` 按玩家实例去重，同一实例在排队、等锁和执行期间最多有一个扫描任务。

普通业务占用或回收名额不足时，心跳和信箱仍可执行。排队期间回收条件失效，持锁复查时只取消卸载，仍有效的工作继续执行。普通工作不消耗 `ReleaseBatch`，也不改变释放失败次数。待重试玩家即使本轮只执行普通工作，也继续预留回收名额。

| 分组 | 调度条件 |
|---|---|
| 首次回收 | 离线时间已满足 `OfflineTime`，缓存总量达到 `MemoryPlayer + MemoryRelease`，按剩余名额安排 |
| 失败重试 | 离线玩家的 `ReleaseTimes` 大于零，缓存降到阈值以下也继续重试 |

首次回收名额从快照总数减去 `MemoryPlayer`，再扣除快照中已登记回收的玩家、本轮新投递的被踢玩家、已释放的快照项和待重试玩家，最低为零。仍有失败重试时会为它们预留名额，即使本轮批次无法全部投递。

两组交替使用每轮的 `ReleaseBatch` 个名额，默认 100。某组候选不足时，剩余名额给另一组。
只有一个名额时，两组跨轮交替。被踢的玩家优先释放，不占这批名额。会话到期时优先处理到期事件。

各组按扫描时的心跳时间、玩家键升序排列，从上次成功投递的位置之后开始，走到末尾再从头继续。
后台任务先登记再入队。队列满时撤销该任务的登记，停止本轮投递，不推进游标。
执行池在任务结束时移除登记，包括条件失效、停服跳过和执行失败。

后台回收和停服保存共用玩家的 `ReleaseTimes`，只累计释放失败次数。持锁复查通过后，若请求处理或卸载失败、发生 panic，或因信箱仍有事件推迟释放，本轮加一。
成功卸载、主动给业务让路、条件失效和普通心跳都不改变计数。`Connected` 成功后清零，包括登录、重连和顶号。
每次释放都执行完整的请求周期。已推进到离线状态的玩家不会重复触发断线和离线事件。
满足释放条件后，将 `StatusOffline` 或 `StatusTerminated` 通过 CAS 改为 `StatusReleased`，
执行 `Unload` 并移出管理器。卸载失败会恢复卸载前的状态。
管理器 Range 在读锁下复制指针，解锁后才执行回调。已拿到旧指针的调用方取得玩家锁后必须先检查拒绝态。

### 后台执行池

`daemon` 是**单协程**，而三种迁移都要抢玩家锁、都可能很慢（`disconnect`/`offline` 要触发业务
的下线事件，`released` 还要在锁内做一次 BulkWrite 落库）。串行跑的话，一次退潮 N 个玩家就是
N 次「等锁 + DB 往返」首尾相接，**扫描周期直接被最慢的那个玩家决定**。

普通异步业务和扫描任务共用 `background_pool.go` 的执行池。只有扫描任务按玩家实例去重。
三条性质让这件事安全，缺一条都不能这么改：

| | |
|---|---|
| 状态检查 | 执行池持锁后复查心跳、会话截止时间和玩家状态，跳过失效的迁移 |
| 互不相干 | 玩家之间独立，谁先谁后不影响结果 |
| 可重试 | 队列满时保留状态，下一个 tick 按当前条件重新收集 |

**daemon 非阻塞投递**。后台执行池和停服执行池分别调度绑定玩家实例的 `background`，由它调用一次 `p.Lock()`，
在同一把锁内完成条件复查、`Reset`、工作回调、`Submit`、`Release` 和可选的卸载。
等锁期间会占用一个执行协程。取锁后若已开始停服，扫描任务直接跳过，由停服执行池负责保存。

`Inbox` 是玩家的固定值字段，加载时调用 `p.Inbox.Init(p.Updater)`，懒加载转正时保留事件队列和监听冷却时间。
信箱只有 `p.Inbox.Pending()` 可以在玩家锁外调用。已有扫描任务的实例在后续扫描中跳过，普通 UID 业务不阻止信箱消费。

心跳、回收和停服保存直接使用扫描到的玩家实例，与 `Background` 共用回调执行和提交逻辑。心跳按顺序传入 `heartbeat`、`flushInbox`，
停服保存传入 `disconnect`、`offline`、`flushInbox`。回收和停服保存都在 `Release` 完成后、解锁前尝试卸载。
断线、离线、到期踢人和停服补发下线事件产生的修改，与本轮信箱处理结果一起提交。没有待处理事件的状态迁移也会提交。
`Reset` 失败会跳过业务并保留待处理事件。批写失败时，Updater 在下次 Reset 重试残留批次，已派发的监听不会重放。

`Inbox.Flush()` 每次只消费一批。若监听、提交或 Release 期间又有事件入队，此前的失败次数加上本轮仍未达到 `Options.ReleaseLimit`
时返回 `ErrInboxPending`，保留玩家等待下一次回收或停服保存。达到上限后仍须成功提交和卸载，
卸载成功时清空本轮新增的待处理事件并记录告警。`Reset`、业务回调、`Submit` 或 `Unload` 失败均保留玩家。

### 优雅关闭

1. 运维调用 `Shutdown.Flush()` 发起一轮保存。系统停服时，`yyds.Module.Close()` 调用 `Shutdown.OnStopping()`，接手正在执行的保存，或直接启动一轮。已成功则跳过保存。
2. Flush 先取消结算脚本（通过 `Go/Ticker` 启动），等脚本退出、`Shutdown.Occupied.Get()` 归零后再获取玩家快照，由独立执行池调用 `flush(p)` 补下线事件、落库并移出管理器。等待脚本或请求超时，本轮直接失败，跳过玩家保存。
3. 玩家保存失败时，未完成的数据库操作留在各自的 Updater 队列中。Flush 按间隔重试剩余玩家。
4. 尚未释放的玩家留在管理器中，同一轮内按 `FlushRetryInterval` 重试。若本轮失败，`Module.Close()` 返回错误，进程保持在 `Stopping`，等待下一次退出信号或 `cosgo.Close()`。每轮重新计算 `FlushTimeout`，已释放的玩家不会重复保存。
5. daemon 在扫描、投递和取得玩家锁后检查 `Shutdown.Healthy()`。停服开始后停止新一轮扫描和投递，跳过积压的扫描任务，进入 Failed 或 Reset 也不恢复。已接收的同步和异步业务继续执行，停服保存等待同一把玩家锁。全局 SCC 取消后，daemon 调用 `backgrounds.stop()` 等待执行池退出并清理积压任务和登记。

`Shutdown.Occupied` 统计在途玩家数据操作。RPCX 入口不计数。无论请求来自内网还是客户端，`Get/Caller`、`Load/Login` 和 `Locker` 分别在 `get`、`load` 和 `newBatch` 的准入检查前登记，退出时归还。批量锁按批次计数，覆盖排队、等锁和 `done` 回调。嵌套操作独立计数。

`Background` 的同步和异步业务在排队或等锁前独立登记，加载时不重复计数。心跳、回收和停服保存不计入。已登记的操作不能同步等待本轮 Flush 完成，否则会等待自身退出。

**`FlushTimeout` 是每次 Flush 的调度预算。** 脚本和请求收尾、首次保存、等待和重试共用一个截止时间。到期后停止派发新玩家和重试，等已开始的保存结束后再判定结果。全部释放则为 `Success`，还有未释放或未派发的玩家则为 `Failed`。运维可在进程仍运行时通过 `Reset` 后再发起 `Flush`。等待玩家锁或数据库写入可能让实际耗时超过预算。

每次保存结束打印一行汇总，例如 `玩家停服保存:total=120 released=118 remaining=2 locked=1 failed=2 elapsed=35s`。
重试结束后仍有玩家未释放时，逐个打印 `玩家停服保存失败 uid=… reason=…`，包括超时未调度的玩家。

`Shutdown.Report()` 返回本次 Flush 最近一次完成的保存报告。每次重试完成后覆盖上次报告，`Failed` 列出该次未释放玩家的 UID 和原因。
系统停服失败后可查本轮报告。复位或新一轮开始时清空报告。首次保存完成前、等待脚本或请求超时，`Report()` 返回 `nil`，`shutdown_progress` 省略 `report` 字段。等待超时原因见服务端日志。

### 结算脚本(业务后台任务)

**项目里的后台脚本(结算巡检、订单扫描之类)一律优先用关机模块提供的入口**,不要裸起 goroutine:

```go
yyds.SGO(func(ctx context.Context) { … })                     //一次性脚本
yyds.Ticker(5*time.Second, func(ctx context.Context) { … })   //轮次脚本,返回 CancelFunc
// 等价:yyds.Shutdown.Go(...) / yyds.Shutdown.Ticker(...)
```

- 脚本跑在 `Shutdown` 自己的 scc 组里。**ctx 被取消时脚本应尽快返回**，为玩家保存留出时间。
- 脚本注册和 Flush 关门使用同一把锁。先注册成功的脚本由 Flush 等待收尾。关门后 `Go` 返回 false，`Ticker` 返回空取消函数，不再启动协程。
- 框架管道(批量锁、玩家访问、daemon 扫描)的停服感知已内化,不要拿 `Go` 去包它们。

### 停服运维六接口

运维停服流程(拉网关闸→等就绪→保存→查排空→关服,强退兜底)每一步在框架侧都有一个口子,
gomcp 六工具一一对应，`yyds.Shutdown` 与 `players.Shutdown` 共享同一个实例。
状态机:`None`(正常运行,唯一可注册脚本的态)→`Flushing`→`Success|Failed`;`Failed`→`Reset`→可再 Flush。

| 接口 | 语义 |
|---|---|
| `yyds.Shutdown.Flush()` | 拉闸并保存数据，进程继续运行。调度预算 `FlushTimeout` 耗尽后停止派发和重试，等待在途保存结束 |
| `yyds.Shutdown.Occupied.Get()` | 查询在途玩家数据操作数，含排队和等锁中的操作 |
| `yyds.Shutdown.Progress()` | 返回当前状态，与 `Status()` 相同。`success` 表示已排空，保存明细见 `Report()` |
| `yyds.Shutdown.Close()` | 仅在保存成功后异步发起关机，返回值表示本次请求是否已受理。模块关闭失败后可以重试。 |
| `yyds.Shutdown.Force()` | 直接调用 `os.Exit(1)` 终止进程，跳过保存、模块关闭和 defer。未保存的数据和未刷盘的日志可能丢失 |
| `yyds.Shutdown.Reset()` | 仅在进程进入 `Stopping` 前允许从 `Failed` 复位并重试。`Stopping` 和 `Stopped` 阶段拒绝复位，保留失败状态和报告 |

- 每轮只有一个调用方能发起 Flush。成功后可 Close，失败后可 Reset 再试或 Force 强退。
- `shutdown_force` 可在任何状态下强退，进程可能在 MCP 响应送达前退出。
- 在 Linux 上，`kill PID` 默认发送 `SIGTERM`。正在关机时重复发送不会并发保存。收到失败告警后再次发送可重试失败的模块。`kill -9 PID` 会立即终止进程，未保存的数据可能丢失。
- Success 口径达成后玩家已全部释放,GM/内网查玩家只能查库

### 退出自检

（已移除,2026-12-24 两轮:先是随停服六接口定稿删除项目侧零接线的 `yyds.ShutdownCheck`;
同日调度器收口后退出结论行完全归宿主停服编排(项目侧 Coordinator),框架侧判读口=`Shutdown.Status()`。）

## 配置参数

```go
players.Options.Heartbeat      = 5    // 守护协程扫描间隔（秒）
players.Options.ConnectedTime  = 120  // Connected 状态无心跳超时（秒）
players.Options.DisconnectTime = 120  // Disconnect 状态超时（秒）
players.Options.OfflineTime    = 60   // 首次回收前的离线时间（秒）
players.Options.MemoryPlayer   = 2000 // 常驻内存玩家数量
players.Options.MemoryRelease  = 100  // 回收触发余量，缓存 >= MemoryPlayer + MemoryRelease 时开始清理
players.Options.ReleaseBatch   = 100  // 每个 tick 释放一批的大小
players.Options.ReleaseLimit   = 3    // 此前失败次数加本轮达到该值时，新事件不再推迟释放
players.Options.FlushTimeout   = 30 * time.Second // 调度预算，含脚本收尾、首次保存和重试
players.Options.FlushRetryInterval = 5 * time.Second // 保存失败的重试轮间隔
players.Options.MigrateWorker  = 4    // 后台和独立停服执行池各自的并发度
yyds.Shutdown.Force()                 // 立即以退出码 1 终止进程
yyds.Shutdown.Flush()                 // 发起停服保存(拉闸+数据,不关进程)，见「停服运维六接口」
```

`batchLock` 容量固定为 1，从取得批量操作资格到释放玩家锁、执行完 `done` 回调，全程只允许一批执行。
排队最多等待 5 秒，超时返回 `await.ErrTimeout`。这 5 秒只用于排队，取得资格后不再计时。
正常 Flush 允许已准入的批次收尾。全局 SCC 取消时，仍在排队或等待玩家锁的批次会归还已取得的锁，
跳过业务和收尾回调，返回 `ErrServerClosed`。已经开始的业务回调会继续执行到返回。

`MigrateWorker` 的瓶颈在**数据库**而不是 CPU（`released` 每个玩家一次 BulkWrite），
别按核数设，按库扛得住多少并发写来设；停服时的全量落库用的也是这个值。

## 代码结构

```
players/
├── default.go     // 入口，Start/Get/Load/Login/Locker 等公开 API
├── manage.go      // 玩家管理器 + 单玩家取用（get / load）
├── background.go  // 按 UID 或玩家实例执行请求，统一管理锁、提交、清理和卸载
├── background_pool.go // 异步执行池、业务登记、扫描任务去重
├── batch.go       // 批量锁：同时取得多个玩家（context.Mutex 的底座）
├── service.go     // 可服务性判定（启动状态 + 维护开关）
├── daemon.go      // 守护协程、状态迁移和卸载
├── recycling.go    // 扫描玩家、计算回收名额、轮转生成任务
├── shutdown.go    // 停服调度器：状态机、脚本组收尾、独立保存池、重试与超时
├── preload.go     // 启动时预加载活跃玩家
├── options.go     // 配置参数
├── events.go      // 生命周期事件定义
└── player/        // Player 结构体、状态常量、玩家锁、核心方法
```
