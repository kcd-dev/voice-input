**1 结论**

第一阶段采用**本地有限状态机 + VAD 自动断句 + 分段上传**的方案，实现 `listen-auto` 模式。  
保持 `record-once` 不变，后端继续使用现有 `/upload` 接口（不做真流式改造）。  
核心目标：在客户端本地完成语音起止判断和分段，尽量减少用户手动操作，同时避免后端变更。

---

**2 状态机：状态、转移、计时器**

**状态定义**（6个状态）：

- `Idle`：完全空闲
- `Recording`：持续采集音频（buffer 中）
- `Speech`：已检测到语音，正在积累
- `SilencePending`：语音后进入静音观察期
- `Uploading`：当前段正在上传（允许并行新录音）
- `Error`：异常恢复态

**状态转移**（主要路径）：

```
Idle --start(listen-auto)--> Recording
Recording --VAD_SpeechStart--> Speech
Speech --VAD_SilenceStart--> SilencePending
SilencePending --SilenceTimeout--> Uploading + ResetToRecording
Speech --MaxDuration--> Uploading + ResetToRecording
Uploading --UploadDone--> Recording（listen-auto 模式）
Uploading --UploadDone--> Idle（record-once 模式）
任意态 --Stop--> Idle
Uploading 期间发生新语音 --保持 Uploading，缓冲新音频
```

**关键计时器**（全部在本地运行）：

- `silence_timer`：进入 SilencePending 后启动
- `max_segment_timer`：进入 Speech 后启动
- `min_speech_timer`：进入 Speech 后启动（防抖）

---

**3 默认参数表**

| 参数                    | 默认值     | 单位   | 说明                              |
|-------------------------|------------|--------|-----------------------------------|
| `silence_duration`      | 1100       | ms     | 静音持续超过此值判定句尾          |
| `max_segment_duration`  | 22000      | ms     | 单段最大长度，超时强制上传        |
| `min_segment_duration`  | 450        | ms     | 低于此值丢弃（防噪声）            |
| `vad_threshold`         | 0.55       | -      | VAD 置信度阈值                    |
| `pre_buffer_ms`         | 250        | ms     | 语音开始前回溯缓冲                |
| `post_buffer_ms`        | 150        | ms     | 静音结束后追加缓冲                |
| `upload_timeout`        | 15000      | ms     | 单次上传超时                      |
| `max_pending_uploads`   | 2          | 个     | 同时排队的上传任务上限            |
| `noise_floor`           | 0.08       | -      | 简单能量下限（辅助 VAD）          |

---

**4 边界处理**

- **短暂停顿**：采用 `silence_duration` + 能量双重判断。短暂停顿（<600ms）不触发 SilencePending。
- **长句**：`max_segment_duration` 到达时立即切段上传，当前录音 buffer 清空后继续 `Recording` 状态。新段从 `pre_buffer` 开始。
- **噪声误触发**：
  - 必须同时满足 `min_segment_duration` + `vad_threshold` + 能量阈值。
  - 连续触发 3 次短段后进入短暂冷却（5s）。
- **太短片段**：`< min_segment_duration` 的段直接丢弃，不上传。
- **连续多句**：`Uploading` 成功后立即回到 `Recording`，不等待用户操作。上传使用独立 goroutine，不阻塞录音。
- **上传慢但继续录音**：
  - 录音线程与上传线程完全分离。
  - 上传慢时最多允许 `max_pending_uploads` 个任务排队，超过则丢弃最老的待上传段（记录日志）。
  - 始终保持音频采集不断。

---

**5 Go 模块拆分**

建议拆分（按职责）：

- `pkg/audio`：音频采集（macOS 侧封装）、环形缓冲、预处理
- `pkg/vad`：VAD 封装（能量 + 轻量模型接口），暴露 `SpeechStart`/`SpeechEnd` 事件
- `pkg/statemachine`：纯状态机（不包含音频逻辑），通过 channel 接收事件
- `pkg/uploader`：分段上传客户端（复用现有 `/upload` 逻辑），支持重试与队列
- `internal/listen`：`listen-auto` 控制器，编排状态机 + VAD + 上传
- `internal/recordonce`：保留原有 `record-once` 实现（尽量复用 `pkg/audio` 和 `pkg/uploader`）
- `pkg/types`：公共事件、配置、段结构定义

录音与处理使用独立 goroutine，通过 channel 通信，避免阻塞。

---

**6 测试用例表**

**单元测试（状态机）**
- 正常语音→静音→上传→继续录音
- 达到 max_duration 强制切段
- 上传失败后状态恢复
- 快速连续起停（防抖）

**VAD 事件序列测试**

| 序号 | 输入事件序列                          | 预期行为                     |
|------|---------------------------------------|------------------------------|
| 1    | Speech(1.2s) + Silence(1.5s)         | 上传 1 段                    |
| 2    | Speech(0.2s) + Silence(2s)           | 丢弃（短于 min）             |
| 3    | Speech(18s) + Silence(0.8s)          | 达到 max 强制上传            |
| 4    | Speech(3s) + Pause(0.4s) + Speech(2s)| 视为同一段，不提前上传       |
| 5    | 噪声脉冲(3 次)                       | 无上传                       |

**集成 Smoke 测试**
- `listen-auto` 启动后说一句完整话，检查收到转写
- 说两句之间有 1.2s 停顿，验证产生两次上传
- 上传期间继续说话，验证新音频被正确记录

**人工验收要点**
- 自然对话断句准确性（中文、英文）
- 长句是否自然切分
- 背景有轻微噪声时的误触发率
- 上传卡顿时是否仍能继续采集

---

**7 风险与不做项**

**风险**：
- VAD 在不同麦克风、环境下的准确性差异较大（尤其是中文）
- 网络不稳定时上传队列可能短暂积压
- macOS 音频权限和采样率切换可能引入额外延迟
- 极端情况下（极快语速 + 极短停顿）断句效果可能不如人工触发

**本阶段明确不做**：
- 后端改为真流式（保持 `/upload`）
- 实时显示中间结果（仅最终段返回）
- 复杂降噪 / 回声消除
- 多设备音频路由处理
- 持久化录音历史或离线缓存
- 自动语言检测（先固定或沿用现有逻辑）

此方案聚焦于“本地状态机 + VAD 分段”这一最小可验证闭环。
