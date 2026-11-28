# 收藏同步参数修复（2026-11-28）

## 现象与复现

本机已安装的 MyGuo 0.1.17 持续报告收藏更新接口返回
`code 100103: parameter invalid`。使用本机现有会话调用当前代码，收藏列表读取
成功，收藏写入失败，说明本次问题不需要通过重新登录或清空本地数据处理。

本地还积压了两条取消收藏操作。`syncRemoteFavorites` 会先同步待处理操作，
一旦写入失败便返回，因此该参数错误也阻断了后续云端收藏列表刷新。

## 对照与修复

以本机提供的「红果短剧 2.app」1.2.33 为对照，使用 REA 检查原生二进制与 Go
元数据。深度分析引擎受到本机 Apple Events 授权限制，随后通过 Mach-O 的 Go
函数表和 ARM64 反汇编定位 `hgapi.(*Client).SetFavorite` 的请求构造流程。
静态分析用于定位字段，修复后的实际请求与云端读回用于确认行为。

原实现将 `book_id`、`book_type`、`modify_time` 放在请求顶层，而
`update_bookshelf_video_list` 中的条目只有 `is_cancelled`。

修复后的有效结构为：

- 顶层保留 `is_cancelled: false` 和既有 `shark_param`，增加 `shark_extra: null`。
- 每个 `update_bookshelf_video_list` 条目包含字符串 `book_id`、`book_type: 2`、
  毫秒时间戳 `modify_time` 和数值 `video_shelf_operate_type`。
- 收藏使用操作类型 `0`，取消收藏使用操作类型 `1`，不再使用条目级 `is_cancelled`。

改动集中于 `internal/hgapi/progress_payload.go`，沿用现有签名、压缩、凭据绑定、
队列确认和完整列表校验逻辑，没有清除队列来绕过失败。

## 验证结果

- 修复前，同一会话可读取云端收藏，旧结构的写入请求返回 `100103`。
- 修复后，对已收藏条目再次执行收藏成功，云端读回确认状态保持正确。
- 更新本机 `/Applications/MyGuo.app` 后，正常应用同步流程自动完成积压的两条
  取消操作，待同步队列归零。
- 安装版详情页的取消收藏按钮可用，随后云端读回确认取消生效。排查中参考 App
  自动切集导致的测试新增收藏已撤销；最终本地与云端均为 13 部收藏。
- `go test ./... -count=1`：39 个包、1210 项测试通过。
- `CGO_ENABLED=0 go build` 成功，`./build-install.sh` 完成打包、签名校验、
  旧 App 备份、安装与启动。

回归测试覆盖字段层级、书籍类型、时间戳、操作类型以及快速切换时最新意图仍能
发送。读取本机凭据的临时在线诊断测试已删除；上述线上结果只代表本次验证时点。
