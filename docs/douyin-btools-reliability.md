# 抖音开播检测的共享熔断问题

调查背景：[issue #1207](https://github.com/bililive-go/bililive-go/issues/1207)。报告涉及 bililive-go v0.8.2 与 biliLive-tools 3.1.2-bgo.2。

## 根因与修复位置

biliLive-tools 的 `/bgo/live-info` 调用全局 `APILoadBalancer`。旧实现把所有房间的失败累计到同一端点，达到阈值后仍允许此前在途的失败增加计数，并重新计算指数冷却。以默认参数计算，失败计数达到 17 时，冷却约为 14 小时 36 分钟。

端点到期后直接恢复全部请求，缺少单请求探测；一次查询也可能重复选择同一个端点。此外，BGO 路由没有传入 `uid`，`mobile`、`userHTML` 实际会回退到 `web`，不能把这三种选择视作三个独立上游。

直接取流 `/bgo/stream-info` 默认走 `web`，绕过上述共享状态。因此取流成功和开播检测因本地熔断失败可以同时出现。

根因修复必须进入 [biliLive-tools 源码](https://github.com/kira1928/biliLive-tools/tree/for-bgo/packages/DouYinRecorder/src/loadBalancer)，再构建新的工具包。本仓的错误传递改动能够独立兼容旧工具，但**仅升级 Go 程序不会修复旧工具包内的熔断状态机**。

配套依赖修复见 [biliLive-tools PR #2](https://github.com/kira1928/biliLive-tools/pull/2)，包括：

- 冷却固定且有上限，默认 3 分钟；熔断和手动重置推进状态代次，忽略旧请求对新状态的修改。
- 到期只允许一个恢复探测；探测成功才恢复普通请求。正常 `living:false` 同样清零连续失败计数。
- 一次查询去重，没有有效 `uid` 时排除会退回 `web` 的两个端点。
- BGO 检测和取流共用 12 秒总预算，调用方断开或超时后，把取消传到实际 Axios 请求；预算覆盖多端点回退。
- 返回稳定错误码、错误分类、端点、上游 HTTP 状态和可用时的下次探测时间。

## Go 侧诊断

非 200 响应最多读取 16 KiB 错误正文，仅输出经过验证的字段。正常的小错误响应仍会读到 EOF，以便复用 HTTP 连接；异常大正文不再无界排空。

| 诊断字段 | 含义 |
| --- | --- |
| `BGO_BALANCE_COOLDOWN` | 本地可用端点全部冷却 |
| `BGO_BALANCE_BUSY` | 恢复探测忙或没有启用的端点 |
| `BGO_BALANCE_UPSTREAM` / `BGO_UPSTREAM` | 本次上游查询失败 |
| `BGO_REQUEST_TIMEOUT` | 查询总预算耗尽 |
| `BGO_REQUEST_CANCELED` | 调用方取消 |
| `kind=http/timeout/parse/network/unknown` | 上游失败类别 |
| `api`、`upstream_status`、`retry_at` | 有效的端点、HTTP 状态、下次探测时间 |

旧工具只有 `error` 文本时，识别已知的全端点不可用、HTTP 444 等状态码、HTML 解析失败，以及 issue 中临时补丁的错误码。未知正文保留 HTTP 状态，不把原始异常消息放入日志或前端，防止泄漏 Cookie、签名 URL 和 HTML。

查询失败仍然返回错误，不能伪装成正常下播。Go 现有房间失败退避保持原有行为；此改动展示 `retry_at`，不据此改变调度策略。

## 发布与验证范围

[4.1.0-bgo.2](https://github.com/kira1928/biliLive-tools/releases/tag/4.1.0-bgo.2) 已包含上述熔断修复。当前默认工具为 [4.1.0-bgo.5](https://github.com/kira1928/biliLive-tools/releases/tag/4.1.0-bgo.5)，配套 Node.js v22.23.4。已安装的已知旧版会自动升级，显式固定的版本和自定义工具保持不变。

[问题 #1276](https://github.com/bililive-go/bililive-go/issues/1276) 涉及部分不支持硬件除法指令的 ARMv7 设备。4.1.0-bgo.1 至 4.1.0-bgo.4 在启动时加载绘图库，可能因非法指令（SIGILL）反复退出，导致抖音直播间一直显示“初始化中”。4.1.0-bgo.5 改为仅在绘制高能进度条时加载 Canvas，Linux ARMv7 包同时使用兼容版绘图库。此前为绕过此问题手动锁定旧版的用户，升级 BGO 后可在工具管理中取消 biliLive-tools 和 Node.js 的版本锁定，重启后生效。

回归测试使用可控的并发请求、虚拟时间及本地 HTTP 服务，不依赖真实抖音房间。覆盖迟到失败、迟到成功、探测并发、重置隔离、取消、正常下播、端点去重和错误脱敏。

上游 444 的成因及 HTML 页面异常仍未确定。本次不把 issue 中的实验性队列和并发参数设为通用默认值，也不重新启用 Go 当前关闭的平台串行限流。大规模房间的稳态请求速率与长期漏检率仍需实际部署观察。

## 选择真原画和其他抖音直播流

[问题 #1268](https://github.com/bililive-go/bililive-go/issues/1268) 涉及取流接口。原接口只给出默认播放地址，即使上游同时提供多个档位，录制器也无法切换。

展开直播间的「运行时信息」，在「可用流列表」中按画质、格式和编码筛选。仅提醒的房间开播后可点击「获取可用流」。点击「应用」保存下次录制的偏好，录制中点击「切换」会先保存当前文件。也可在房间配置或抖音平台配置中指定偏好。

```yaml
stream_preference:
  quality: real_origin
  attributes:
    format_name: flv
```

- 未设置选流偏好时优先真原画（`real_origin`）。仅当两档标称宽高都有效且原画（`origin`）的总像素数更大时，默认选择原画。同档位优先分辨率较高的线路，像素数相同时优先 FLV。`ao` 是音频流，仅在明确选择时使用。
- 本地工具接口 `GET /bgo/stream-info?platform=douyin&roomId={房间号}&streams=1` 在保留 `stream` 的同时返回 `streams`，每项包含 `quality`、`name`、`format`、`url`、`onlyAudio` 和可选的编码、分辨率、码率及帧率。旧工具只有 `stream` 时仍可录制默认流。
- 真原画（`real_origin`）通常从 `ao` 地址移除 `only_audio=1` 得到。缺少独立的分辨率时，工具使用房间的 `stream_url.extra.width` 和 `height` 作为真原画的标称宽高。选流时无需额外连接直播流，实际分辨率、编码和码率以录制探测为准。
- 真原画启动探测限时 6 秒。FLV 在同一条连接上等待首帧，最多缓存 8 MiB，已读字节会继续交给下载器。HLS 检查首个媒体段中的 H.264 或 H.265 视频数据，TS 最多读取前 512 KiB，fMP4 最多读取 8 MiB，并按初始化段的轨道 ID 匹配视频样本。仅有视频轨声明或编码参数无法通过检查。
- 探测失败或下载器退出时本次录制没有非空产出，会优先回退到原画 FLV。用户主动停止、取消录制或已经有本次产出时不会回退。

<details>
<summary>查看录制中的选流界面</summary>

下图中原画和真原画都标称 1088×1920。未设置选流偏好时，录制器选中第 10 路真原画 FLV，列表用绿色标出当前线路。可选流的数量和顺序因直播间而异。

![抖音可用流列表，原画和真原画的标称分辨率相同，已选中真原画](assets/douyin-stream-selection.png)

</details>

### 2026-12-13 验证记录

Linux amd64 上取消固定 4.1.0-bgo.2 后，BGO 自动下载并启动了 4.1.0-bgo.3。通过 Web 界面在一个仅提醒的公开房间获取到 12 路候选，应用真原画并开始录制，再切回原画。FFprobe 对同场直播的检查结果如下，未记录房间标识或带签名的地址。

| 检查方式 | 原画 FLV | 真原画 FLV |
| --- | --- | --- |
| 同一份上游响应中的两路地址 | H.264，720×1270，2000 kb/s | HEVC，1088×1920，2560 kb/s |
| 稍后使用正式包切换录制，检查输出文件 | H.264，1088×1920，2560 kb/s | HEVC，1088×1920，2560 kb/s |

另验证了超清 HLS 和高清 FLV。固定旧版工具时仍能录制默认流。真原画缺失、HTTP 404、纯音频、无效内容等场景由本地 HTTP 服务模拟，使用 FFmpeg 录制后检查输出视频，测试见 `TestTryRecordFFmpegDouyinFallback`。
