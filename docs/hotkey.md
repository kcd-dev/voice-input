# 全局热键接入

当前项目提供两种热键接入方式：

1. 用 Raycast / Alfred / Keyboard Maestro / macOS Shortcuts 绑定 CLI 命令。
2. 编译并运行仓库内的 Swift 菜单栏原型 `mason-voice-hotkey`。

如果你是第一次使用，推荐先用第 1 种方式，简单、稳定、容易排查。

## 推荐绑定命令

自动停顿识别，说完一句后自动上传并退出：

```bash
mason-voice-input listen-auto --once
```

固定录音 8 秒：

```bash
mason-voice-input record-once --duration 8
```

只写剪贴板，不自动粘贴：

```bash
mason-voice-input listen-auto --once --no-paste
```

## macOS Shortcuts 方案

1. 打开 Shortcuts（快捷指令）。
2. 新建快捷指令，例如命名为 `Mason Voice Input`。
3. 添加动作：`Run Shell Script`。
4. 填入：

```bash
mason-voice-input listen-auto --once
```

5. 给快捷指令设置键盘快捷键。
6. 首次运行时，根据系统提示授予麦克风和辅助功能权限。

## Raycast / Alfred / Keyboard Maestro

把下面命令绑定为全局热键即可：

```bash
mason-voice-input listen-auto --once
```

如果这些工具找不到 `mason-voice-input`，请填写完整路径，例如：

```bash
$HOME/bin/mason-voice-input listen-auto --once
```

## Swift 菜单栏原型

编译：

```bash
mkdir -p bin
swiftc cmd/mason-voice-hotkey/main.swift -o bin/mason-voice-hotkey
```

运行：

```bash
./bin/mason-voice-hotkey --debug
```

日志：

```bash
tail -f /tmp/mason-voice-hotkey.log
tail -f /tmp/mason-voice-input-launcher.log
```

## 权限

- 麦克风权限：给实际负责录音的程序授权。
- 辅助功能权限：给实际负责粘贴或监听热键的程序授权。

注意：macOS 辅助功能权限看的是程序身份，不只是文件名。裸二进制反复重新编译后，可能出现系统设置里看起来已开启，但进程实际 `trusted=false` 的情况。更稳定的做法是包装成 `.app`，设置 Bundle ID 并签名后授权 `.app`。
