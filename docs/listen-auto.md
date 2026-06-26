# listen-auto 自动停顿识别

`listen-auto` 是第一阶段 VAD 自动断句方案：本地持续监听麦克风，用状态机判断用户是否开始说话、是否停顿结束，然后把切好的音频片段继续上传到现有 `/upload` 接口。后端 faster-whisper 不做真流式改造。

## 状态机

```text
idle -> arming -> speaking -> holding -> finalize -> idle
```

- `idle`：等待说话，维护 pre-roll。
- `arming`：疑似开始说话，连续有声达到 `--start-ms` 才确认。
- `speaking`：正在说话，持续写入当前片段。
- `holding`：检测到静音，等待用户是否继续说。
- `finalize`：静音超过阈值或达到最大时长后切片上传。

上传是旁路队列，不阻塞继续录音。

## 用法

持续监听，按 Ctrl+C 结束：

```bash
mason-voice-input listen-auto
```

只识别第一个有效片段后退出，适合双击 fn / 快捷键触发：

```bash
mason-voice-input listen-auto --once
```

调参：

```bash
mason-voice-input listen-auto \
  --silence-ms 750 \
  --start-ms 180 \
  --min-segment-ms 800 \
  --max-segment-ms 25000 \
  --energy-threshold 0.018
```

## 参数

| 参数 | 默认值 | 说明 |
|---|---:|---|
| `--start-ms` | 180 | 连续有声达到该时长后确认开始说话 |
| `--silence-ms` | 750 | 连续静音达到该时长后封句上传 |
| `--min-segment-ms` | 800 | 有效语音短于该时长则丢弃 |
| `--max-segment-ms` | 25000 | 单段最长时长，超过强制切分 |
| `--pre-roll-ms` | 300 | 保留开头回溯音频，防止漏第一个字 |
| `--energy-threshold` | 0.018 | RMS 能量阈值；误触发多就调高，漏字就调低 |
| `--max-pending` | 2 | 上传队列容量 |
| `--once` | false | 第一个有效片段完成后自动退出 |

## 当前快捷键行为

菜单栏 `mason-voice-hotkey` 的双击 fn 已改为：

```bash
mason-voice-input listen-auto --once
```

如果自动停顿效果不理想，可临时回退到：

```bash
mason-voice-input record-once --duration 8
```
