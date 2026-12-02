# Windows 全屏息屏唤醒冻结调查与恢复边界（2026-12-02）

Issue [#21](https://github.com/zcyoung2000/MyGuo/issues/21) 报告了 Windows 11 上全屏播放时显示器息屏、唤醒后整个窗口无响应。报告只有一次复现，环境包含 Intel/NVIDIA 混合显卡和 ToDesk 虚拟显示适配器。

## 当前证据

- Windows 播放通过 MyGo v0.9.1 `ui.Video`，后端是 Media Foundation `IMFMediaEngine`。视频帧从媒体引擎的 Direct3D 设备复制到与窗口设备共享的纹理。
- MyGo v0.9.1 的 `Power.KeepAwake(reason, true)` 在 Windows 调用 `PowerCreateRequest`，同时申请 `PowerRequestSystemRequired` 和 `PowerRequestDisplayRequired`，返回释放句柄的函数。其用途是阻止系统空闲策略关闭屏幕；播放器原来已在播放且未暂停时申请了这个租约。
- MyGo 的 `OnEnterFullScreen` / `OnLeaveFullScreen` 在 Windows 与 macOS 后端都有实现。新增逻辑在 Windows 全屏期间独立持有显示器租约，因此暂停、缓冲或短暂失去播放状态时仍请求系统不要因空闲策略熄屏；离开全屏和窗口关闭都会释放，租约切换可重复调用。
- 显示器租约不等于恢复机制。用户按显示器电源键、远程桌面/虚拟显示驱动断开并撤掉显示设备等情况可能绕过或终止该请求，不在此保护保证内。
- MyGo 的 DirectComposition 渲染器能监视它自己的 D3D 设备移除并重建合成设备；但 MyGo v0.9.1 的 `ui/video` Media Foundation 引擎另建 D3D 设备，当前代码未见相应的设备移除监听、重置或自动恢复入口。虽然应用播放器可以重新 `Load` 来源以重建引擎，但没有可靠的“显示已恢复且 MF 设备失效”信号来安全触发它。无条件在显示布局变化时重载会打断正常播放，不能证明能恢复 UI 消息泵冻结。
- 因此这次报告的底层卡死根因仍未证实；没有证据区分窗口消息泵/渲染器、MF/D3D 播放设备或虚拟显示驱动。全屏租约是针对自动空闲熄屏的预防性干预，日志是复现诊断；两者都不能据此称为“唤醒后整窗冻结”的修复。

## app 层恢复可行性

- MyGo v0.9.1 的 Windows `Power.OnResume` 来自 `WM_POWERBROADCAST` 的 `PBT_APMRESUMEAUTOMATIC`，也就是系统睡眠后的恢复；`Power.OnSuspend` 对应 `PBT_APMSUSPEND`。自动关闭/点亮显示器本身不等于系统睡眠恢复，MyGo 没有注册 `GUID_MONITOR_POWER_ON` 显示器电源通知，所以这类息屏不保证会触发 `OnResume`。
- `Screen.OnDisplaysChanged` 在 MyGo Windows 后端来自 `WM_DISPLAYCHANGE`。MyGo API 将其定义为显示器添加、移除或分辨率变化；单纯显示器电源状态切换不保证产生这个拓扑事件。远程虚拟显示器断开有时会改拓扑，但不能把它当成每次都可靠的恢复信号。
- app 有重建视频对象的底层操作：Windows `systemPlayer.Load(url)` 在 UI 线程关闭旧 `ui.VideoPlayer`，再通过 `video.OpenURL(url)` 建立新引擎。Controller 现在增加了 resume/display-change actor 入口，用实际 `sourceURL` 重载并保留时钟与播放意图；原有 `fallback` / `recoverStall` 仍只处理 `tick` 能读取到的播放器状态，不会识别 MF 设备移除。
- 更关键的是，Windows playerengine 将 `Load`、`Snapshot` 等操作交给 `mygo.RunOnMain`；MyGo 的 `onMain` 在非主线程发消息到主循环后同步等待。Controller actor 每 100 ms 轮询时会调用 `engine.Snapshot()`。新入口只从 OS 回调向 actor 队列投递命令，不会直接跨线程操作播放器；但若主 UI 线程/消息泵已无响应，事件处理器不会运行，actor 也可能阻塞在主线程快照调用，因而 app 层重建仍无法可靠执行。
- MyGo 的 DirectComposition 设备移除监听只包围窗口合成器自己的 D3D 设备；`ui/video/mf_windows.go` 为 Media Foundation 单独创建 D3D 设备并初始化 `IMFDXGIDeviceManager`，但没有对应的 device-removed 注册或重建事件。窗口合成器恢复不能证明 MF 视频设备也恢复。

Windows app 现在将 `OnResume` 和 `OnDisplaysChanged` 转成非阻塞的 Controller actor 命令。若当前 slot 已显示过首帧，actor 会使用 slot 记录的实际 source URL 重载现有 playerengine（MyGo `systemPlayer.Load` 关闭并重开 MF player），优先保留未完成的 seek 目标，否则使用 Controller 最近发布的位置，并按已知时长钳制，再恢复速率、音量、静音和播放/暂停意图。恢复处理器不向 MF/D3D player 同步调用 `Snapshot`，避免设备卡住时把恢复排队线程也堵在主线程派发上。两个 OS 通知在 2 秒内合并为一次尝试；加载失败时保留明确的播放器恢复错误状态。

这个 hook 是事件触发的一次性最佳努力恢复，不是经设备丢失状态确认的修复。正常系统恢复或真实显示拓扑变化也会重开当前视频，短暂中断播放；没有拓扑/恢复通知的显示器手动熄屏不会触发它。若主消息泵没有分发事件，回调不能运行；若 actor 已阻塞在早先发出的同步主线程 `Snapshot`，恢复命令也无法越过它。测试能证明应用状态与调用顺序，不证明混合显卡或 ToDesk 场景中的 UI 冻结已被修复。

仍需要 MyGo 上游提供的根因级修复是：由 Windows MF 引擎监视其**自己的** D3D 设备移除，并以稳定状态/事件暴露；app actor 可据此触发有界重建，而不是仅凭系统恢复或显示变化推断故障。若 dump/等待链确认整个 UI 消息泵卡死，还必须在 MyGo Windows 渲染/消息循环层定位阻塞并恢复它；app Controller 无法修复自己的执行线程。

## 预防干预与诊断记录

Windows 运行时，`app.log` 记录窗口就绪、全屏进入/退出、系统休眠/恢复、会话锁定/解锁和 MyGo 报告的显示变化。每条记录包含全屏状态、是否请求全屏显示器租约、播放模式、播放/暂停与首帧状态、缓冲/错误标志、播放器时间位置、状态新鲜度，以及显示器数量和几何布局。日志不记录剧名、媒体 URL、设备标识或错误文本。

默认日志路径为 `%LOCALAPPDATA%\myguo\app.log`，按既有策略轮转。下一次复现后请保留该文件及轮转文件，并记录从息屏到窗口无响应的大致时间、音频是否继续、是否发生远程会话断开或显示器连接/分辨率变化。若主线程先已冻结，依赖其消息泵分发的事件记录也可能缺失；缺少事件不能证明系统没有发出通知。

## 验证边界

本阶段增加的 Controller 行为测试覆盖：同一活跃 source 被重载、当前位置被 seek 回去、播放/暂停意图分别保留、同一系统转换的双通知只触发一次。此前全屏租约辅助器的幂等获取/释放另有单元测试。需运行项目测试与 Windows amd64/arm64 交叉构建确认编译。当前开发环境不能复现 issue 所述的 Intel/NVIDIA 混合显卡、ToDesk 虚拟显示适配器和显示器电源状态组合；还需要真实 Windows hang dump/等待链或 MyGo 层的 MF 设备移除事件，才能确认原始卡死层并验证根因修复。
