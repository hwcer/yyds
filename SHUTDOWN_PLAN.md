# 正常停服方案（已并入权威方案稿）

本文件原为 CODEX 草案,2026-12-22 经评审修订后全文并入项目侧权威方案稿:

**ProjectElf `Doc/Server/游戏服停服与提交一致性-框架层方案-讨论稿.md` §F9（停服准备 PrepareShutdown）**

评审修订要点(详见 F9):

- 设计原则:协调靠状态迁移(原子/CAS/状态机),不用 Once/channel/mutex 做流程协调
- cosgo `stop()` 改执行者语义,`phase.Set(Stopped)` 为最后一条语句,主协程为唯一等待点
- 原 §3「残留由原负责方补写」补真空洞:维护期间玩家请求被拒、Reset 无人调,准备核对循环须**主动清欠账**(锁内空请求)
- `Unresolved` 为进程累计口径:历史失败使之后每次准备 FAILED,宁严勿松、运维人工放行
- F5(写入序号)取消,READY 结论过期改由停写状态保证
- 实施终稿为 `players.Flusher` 对象(与关机解耦的可选全量保存编排):
  `players/flusher.go` 的 `type flusher struct` + 全局 `var Flusher = flusher{}`,
  本批为全量保存新增的全部状态(占用计数/准备门/首次报告/准备轮状态机/Unresolved
  回调)统一挂在该实例上;`Flusher.Prepare(maintain)` 轮询式(ok=false 仍在准备/
  ok=true 终态)、`Flusher.Ready()` 便捷查询、`Flusher.Flush()` 首次保存幂等入口;
  maintain=true 拉维护门(幂等,进程退出前不解除)

本文件不再维护,后续以方案稿为准。
