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
| 跨玩家操作 | `context.Mutex().Lock/Async` 成批取锁，全服排一条 `await` 队列防 ABBA |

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

`daemon` 协程随 `Start()` 启动，每 `Heartbeat`（默认 5s）执行一次 `worker` 扫描，负责检测玩家状态变化和内存回收。定时器会扣除 `worker` 自身耗时，使扫描周期稳定在 `Heartbeat` 而非 `Heartbeat + worker 耗时`。进入 `Stopping` 后不再扫描，保存流程见下文。

`worker` 分两段：**先快照、后投递**。`ps.Range` 内只做状态判定并把待迁移玩家收进切片；Range 返回、`Manage` 读锁释放之后，再把 `disconnect` / `offline` / `released` 投给状态迁移执行池（见下方「状态迁移执行池」），daemon 自己只留一个不抢锁的 `recycling`。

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
                                        Recycling Map     等待内存回收
                                              │
                                         (内存压力触发)
                                              │
                                              ↓
                                     Released → Unload    释放资源，从内存移除
```

每次状态转换都会重置心跳时间（`KeepAlive`），下一阶段的计时从零开始。从最后一次心跳到进入回收站，最少需要 **300 秒（5 分钟）**。

在此期间玩家随时可以重新连接，状态会跳回 `Connected`。

### 强制下线（Terminate）

`players.Terminate(p)` 把玩家迁入 `StatusTerminated`，这是**拒绝态**——`player.Denied` 会把它和 `StatusLocked` / `StatusReleased` 一起判为拒绝访问，接入层据此拒绝该玩家的一切请求，`Connected()` 也不再让他上线。欠着的 `EventDisconnect` / `EventOffline` 当场按原状态补发（`Connected` 欠两个、`Disconnect` 只欠 `Offline`、`None` / `Offline` 不欠），`worker` 下一个 tick 直接 `released`，**不走 `Disconnect` / `Offline` 的宽限期**。

```text
任意可上线状态(None/Connected/Disconnect/Offline) ──Terminate──→ Terminated ──(下一个 tick)──→ Released
```

三个要点：

- **必须用状态，不能只改心跳**。接入层在任何判断之前就会 `KeepAlive` 刷新心跳，只改心跳的话玩家发一个包就把踢人无声撤销了。
- **必须覆盖所有可上线状态**，不能只踢 `Connected`。`Connected()` 允许从 `None` / `Disconnect` / `Offline` 复活，掉线但仍在内存里的玩家会顶回来。
- **调用方必须持有玩家锁**，与 `player.Send` 同一契约——补发事件要碰 `Updater`。业务层操作 `c.Player` 时天然满足；踢别人套一层 `Get(uid, func(p){ Terminate(p); return nil })`。不要改成调 `disconnect()`，它内部还会 `p.Lock()` 一次，mutex 不可重入。

`Terminate` 只终结当前会话，释放完成后重新登录是允许的。永久封禁要靠业务侧的落库标记（如 `role.ban`）在登录路径上拦。

### StatusNone 特殊处理

`StatusNone` 是从未上线的玩家（启动预加载或异步读取到内存），不走 `disconnect → offline` 流程，不触发任何事件。心跳超时后由 `recycling()` 直接将状态设为 `StatusOffline` 并加入回收站。

### 内存回收策略

回收站中的玩家不会立即被销毁，而是根据内存压力按需释放：

```
触发条件: 缓存总数 >= MemoryPlayer(2000) + MemoryRelease(100)
释放顺序: 按心跳时间升序，优先释放最久未活跃的玩家
释放目标: 将缓存总数降至 MemoryPlayer 以下
分批释放: 每个 tick 释放一批 ReleaseBatch(100) 个，没轮到的顺延到下个 tick
```

两个旋钮各管一件事：`MemoryRelease` 是**触发余量**（超出 100 才开始清理，留这段是为了避免在阈值上反复横跳），`ReleaseBatch` 是**一批的大小**（每个 tick 清 100 个）。

分批是因为每个脏玩家一次 BulkWrite——一次退潮把上千个的落库同时压给数据库不是好主意，状态迁移执行池的队列也吃不下。⚠ `ReleaseBatch` 的零值是致命的（一个都放不掉，内存只涨不跌），`Start` 里有兜底。一批放满了仍有积压时会打一条 `logger.Trace`，避免从监控指标上看像是「清不动」。

释放时先取玩家锁，再将 `StatusOffline` 或 `StatusTerminated` 通过 CAS 改为 `StatusReleased`。
锁内完成 Reset、Unload 和管理器删除，失败还原原状态。管理器 Range 在读锁下复制指针，解锁后才执行回调，
所以取玩家锁时不持有管理器读锁。已拿到旧指针的调用方取得玩家锁后必须先检查拒绝态。

### 状态迁移执行池

`daemon` 是**单协程**，而三种迁移都要抢玩家锁、都可能很慢（`disconnect`/`offline` 要触发业务
的下线事件，`released` 还要在锁内做一次 BulkWrite 落库）。串行跑的话，一次退潮 N 个玩家就是
N 次「等锁 + DB 往返」首尾相接，**扫描周期直接被最慢的那个玩家决定**。

所以 daemon 只负责判断"谁该迁移到哪个状态"，迁移动作本身投给执行池（`migrate.go`）。
三条性质让这件事安全，缺一条都不能这么改：

| | |
|---|---|
| CAS 守卫 | 三个迁移函数第一件事都是 CAS 翻状态，重复投递是空操作 |
| 互不相干 | 玩家之间独立，谁先谁后不影响结果 |
| 可重试 | 没投出去、或执行失败的，状态不变，下一个 tick 会重新收集到 |

**投递非阻塞**（`select + default`）——阻塞就违背了整件事的目的。队列满时放弃本轮投递，
并打一条 `Trace`；持续出现说明数据库慢或 `MigrateWorker` 该调大了。

`recycling` 是唯一留在 daemon 协程里的迁移：它只往回收站那张 daemon 私有的表里记一笔，
不抢任何玩家锁、也不碰 `Updater`，投出去反而要给那张表加锁。

### 优雅关闭

1. 进程进入 `phase.Stopping` 后拒绝新访问。装配层在 `EventTypStopping` 调 `Shutdown.Flush()`，此时 scc 尚未取消。
2. 单玩家访问、批量锁（含排队）、daemon 扫描与已投递的迁移任务均在执行前登记。等占用归零后取快照，补断线、离线事件，再按 `MigrateWorker` 并行释放。
3. `FlushTimeout` 只限制等待在途工作的时间。若还有占用，批量锁的目标可能尚未入队或正在临时让锁，整批延后保存：首轮带着占用让位（最终事件 `RetryBusy`）。scc 取消后，daemon 的 `sweep` 排空迁移队列，等归还，再对仍在管理器里的玩家补存。未收到事件时由 `sweep` 自己发起首轮保存。补存和实际写库没有强制超时。
4. 有对象没能释放（数据库不可用、加载未完成等）时**不设时限**：每隔 `FlushRetryInterval` 对仍在管理器里的对象再释放一轮，直到全部释放或经 `Shutdown.Force()` 强制收尾。数据库短暂断开不再丢玩家数据。首轮保存和兜底残扫两条路径都走这一套。
5. 排空检查走 `Shutdown.Progress()`（见「停服运维六接口」）：终态取进度流最终事件的镜像，现场值（管理器剩余/残留队列/未解决计数）按 `CheckShutdown` 口径采样。`Flush.Failed` 保留首次快照，采样的 `Failed` 只列此刻仍未释放的对象及原因，两组明细都含加载中对象。`Locked` 是 `Remaining` 的子集。

#### 发起与进度流

```go
progress, ok := players.Shutdown.Flush() // 关服权限：一轮一次，首个调用者拿到
```

- 关服权限就是对关门标志做 CAS，**不保证调用者唯一**：拿到权限的调用者返回 `(progress, true)`，其余返回 `(nil, false)`——不等、不读流、不拿结果。正常只会发起一次（信号路径上是 `EventTypStopping` 的监听器），谁来发起都行；运维脚本自己发起时自己保存和处理这条流
- 调用方不被阻塞：保存跑在另一个协程里。关门同时就是门——`Serviceable`/`Available`/`Started`、后台任务轮次从此一律拒绝新访问，不依赖 `phase.Stopping`（接口在信号之前发起时靠它关）
- 进度流每轮结束投一件 `RetryEvent`，首轮保存结束前投最终事件（带 `Report`）然后关闭。**只能有一个读者**，取走即没。容量 100，投递永不等待，满了丢最旧的一件，最终事件一定排在最后

最终事件看结果：

| | |
|---|---|
| `RetrySuccess` | 全部释放 |
| `RetryForced` | 强制收尾，没保存的对象在 `Report.Failed`（丢失名单） |
| `RetryFail` | 没存完就不再重试（重试间隔为零），余下的交给退出前的残扫 |
| `RetryBusy` | 还没起轮：等在途归还超时或被强制截断，让位给退出前的残扫 |

每件的 `Error` 是这一轮未释放对象里**出现最多的那个原因**（`RetrySuccess` 为 nil）：写失败的回原始错误；状态不允许释放的回 `ErrNotReleasable`（包装后带状态名，`errors.Is` 可判）；在途未归还的回 `ErrInFlight`。

进度流只覆盖首轮保存。残扫在 `scc.Cancel` 之后，那时流已关闭，只能看日志。

#### 汇总日志

进程退不出去时，等待期间每隔一个重试间隔留一行汇总（`Alert`），运维工具据此判断原因：

```text
玩家停服保存:total=120 released=0 remaining=120 locked=0 failed=120 occupied=3 elapsed=30s
玩家停服保存重试:shutdown-retry=busy round=0 remaining=3 elapsed=30s reason="在途请求未归还"
玩家停服保存重试:shutdown-retry=fail round=3 remaining=12 elapsed=35s reason="connection refused"
玩家停服保存重试:shutdown-retry=success round=5 elapsed=25s
玩家停服保存重试:shutdown-retry=forced round=8 remaining=4 elapsed=1m40s reason="connection refused"
```

- 状态取 `shutdown-retry=`（枚举 `RetryState` 的小写）：`busy` 还没起轮，在等在途占用归还；`fail` 这一轮之后仍有对象没释放，继续重试；`success` 全部释放；`forced` 强制收尾，仍有对象没释放
- `round` 轮次；`remaining` 这一行时仍未释放的对象数（`busy` 为在途占用数，等的就是它）；`elapsed` 自停服保存流程起点起算；`reason` 同进度流的 `Error`，只留出现最多的那一个
- 每轮结果同时进两处：首轮保存的进度流（每轮一件）和这里的汇总行。残扫在进度流关闭之后，只有汇总行
- 首轮逐玩家打 `Players.release uid:…,err:…` 明细，之后的轮每轮只有这一行；首轮一轮就全部释放的只有「玩家停服保存:」那行
- `busy` 有两个来源：首轮保存等在途归还超时（最终事件，`round=0`）；残扫与停服准备里等在途归还（只有汇总行，`round` 为已等待的间隔数）。归还即结束，不等满当前间隔

强制收尾 `players.Shutdown.Force()`：只置位不复位，置位入口由调用方（运维接口）决定。语义是**做完手上这一轮**——标志落在轮间等待里就再起一轮；之后不再等待，带着剩余对象返回，兜底残扫不再起轮。等在途归还的等待同样提前结束，在途请求还持着锁的对象不强等，记为「在途请求未归还」。没保存成功的对象随进程退出丢失，最终事件（`RetryForced`）的 `Report.Failed` 是丢失名单。

`FlushRetryInterval` 为零或负数时不重试，保留原行为：首轮只试一次，随后的兜底残扫再试一次，等待在途归还时不留汇总行。强制收尾照常生效。

自由后台任务（框架管道之外碰玩家数据的协程）用 `Shutdown.Go(f)` 异步执行、`Shutdown.Ticker(interval, f)` 按轮定时执行——这是**唯一**需要调用方感知停服的入口。
每轮都要先登记再判阶段，已进入的任务直到返回才解除占用。长期循环应按轮登记，不能把等待进程取消的整个循环计入在途。
批量锁等框架管道的停服感知已内化（`Locker` 从投递到归还全程计占用），不要再拿 `Go` 去包它们。
没有玩家容器的进程同样等待已登记任务。维护期间内部任务仍可运行。

### 停服运维六接口

运维停服流程（拉网关闸→等就绪→保存→查排空→关服，强退兜底）每一步在框架侧都有一个口子，
gomcp 六工具一一对应；流程编排本身是运维侧的事。实现统一挂在全局
`var Shutdown = &shutdown{}`（指针：根包别名 `yyds.Shutdown` 共享同一实例，值拷贝会分家
atomics），实现留在 players（深度耦合玩家容器、执行池与释放链）：

| 接口 | 语义 |
|---|---|
| `yyds.Shutdown.Flush()` | 拉闸+保存：自己的闸（`closing`，**不是** phase 维护），只处理数据不关进程 |
| `yyds.Shutdown.Occupied()` | 就绪查询：请求入口（handlerCaller，门禁判断之前计数）在途数，归零即就绪。根包收口接线 context 计数（players 不能反向 import context 成环，func 字段注入，与 Unresolved 同款） |
| `yyds.Shutdown.Progress()` | 排空检查：首轮保存是否成功 |
| `yyds.Shutdown.Close()` | 关闭服务器（`cosgo.Close`，自适应：跳过 Flush 直接 Close 也正确） |
| `yyds.Shutdown.Force()` | 强制收尾：做完手上这一轮即回，丢失名单在 `Report.Failed` |
| `yyds.Shutdown.Reset()` | 反悔：Flush 之后不想关服了，放闸再武装 |

- **Flush** 一轮一次（CAS 关服权限）：置位即拒绝新请求与后台任务轮次（客户端入口回
  `ErrServerClosed`），已获准在途做完；等在途→全量释放→按间隔重试（不设时限，见「优雅
  关闭」）。进度流每轮一对，Reset 之后再 Flush 是新一轮，互不串台
- **Progress** 纯读：终态=进度流最终事件镜像（state/round/remaining/reason/report），
  现场值（管理器剩余/残留队列/`Unresolved` 计数）按 `CheckShutdown` 口径采样。判据：
  `state=success` 且 remaining/residual/unresolved 全零即排空；`running` 表示仍在保存
- **Reset** 前置：本轮已出结果（报告就位）且进程仍在服务（phase 到 Stopping 即拒）。
  放闸后客户端恢复可入、后台任务开新轮次，已释放玩家重新登录时从库重建。保存异常中止
  （报告留空）的轮次拒绝 Reset——那是需要人看的现场
- **Close** 阻塞直至退出完成（执行者走完全部停服序）；调用方要先回包再停（如 MCP 工具）
  应另起协程触发
- Flush 之后只有两条路：`Close` 关服或 `Reset` 反悔；停服流程启动（Close/信号）后不可反悔
- READY 口径（排空即就绪）达成后玩家已全部释放，GM/内网查玩家只能查库；此前典型等待为
  数个 daemon 心跳周期

### 退出自检

（已移除，2026-12-24）原 `yyds.ShutdownCheck` 退出自检行机制随停服六接口定稿删除：项目侧
零接线（从未生效），退出时点的结论行由宿主自己的停服编排产出；信号前的运维判读走
`Shutdown.Progress()`。

## 配置参数

```go
players.Options.Heartbeat      = 5    // 守护协程扫描间隔（秒）
players.Options.ConnectedTime  = 120  // Connected 状态无心跳超时（秒）
players.Options.DisconnectTime = 120  // Disconnect 状态超时（秒）
players.Options.OfflineTime    = 60   // Offline 状态进入回收站超时（秒）
players.Options.MemoryPlayer   = 2000 // 常驻内存玩家数量
players.Options.MemoryRelease  = 100  // 回收触发余量，缓存 >= MemoryPlayer + MemoryRelease 时开始清理
players.Options.ReleaseBatch   = 100  // 每个 tick 释放一批的大小
players.Options.FlushTimeout   = 30 * time.Second // 等待占用归零上限
players.Options.FlushRetryInterval = 5 * time.Second // 停服释放失败的重试间隔（零/负不重试）
players.Options.MigrateWorker  = 4    // 状态迁移执行池并发度
players.Shutdown.Force()               // 强制收尾：做完手上这一轮后不再等待，见「优雅关闭」
players.Shutdown.Flush()               // 发起停服保存(拉闸+数据,不关进程)：(进度流, 是否拿到关服权限)，见「优雅关闭」
```

批量锁那条队列的深度与排队超时**不是配置项**（`manage.go` 里的 `batchCap` / `batchTimeout`）——
它们不是需要按项目调的旋钮：队列深度纯粹是突发吸收能力，调大无风险也无收益；排队超时的语义是
「愿意在队列里排多久」而不是「任务最多跑多久」，调大只是把「快速失败」换成「客户端干等」。
而真正想提吞吐的人会盯上的那个旋钮——worker 数——恰恰不是选项，单 worker 就是防 ABBA 机制本身。

`MigrateWorker` 的瓶颈在**数据库**而不是 CPU（`released` 每个玩家一次 BulkWrite），
别按核数设，按库扛得住多少并发写来设；停服时的全量落库用的也是这个值。

## 代码结构

```
players/
├── default.go     // 入口，Start/Get/Load/Login/Locker 等公开 API
├── manage.go      // 玩家管理器 + 单玩家取用（get / load）
├── batch.go       // 批量锁：同时取得多个玩家（context.Mutex 的底座）
├── service.go     // 可服务性判定（启动状态 + 维护开关）
├── daemon.go      // 守护协程：扫描收集状态迁移，退出时残扫（sweep）
├── migrate.go     // 状态迁移执行池（daemon 只收集，迁移在这里跑）+ 停服释放
├── shutdown.go    // 停服保存：关服权限、进度流、重试、强制收尾、停服准备
├── check.go       // 退出核对采样（CheckShutdown）
├── preload.go     // 启动时预加载活跃玩家
├── options.go     // 配置参数
├── events.go      // 生命周期事件定义
└── player/        // Player 结构体、状态常量、玩家锁、核心方法
```
