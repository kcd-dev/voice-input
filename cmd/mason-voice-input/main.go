package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	APIURL        string `json:"api_url"`
	SSHHost       string `json:"ssh_host"`
	LocalPort     int    `json:"local_port"`
	SSHRemoteHost string `json:"ssh_remote_host"`
	SSHRemotePort int    `json:"ssh_remote_port"`
	Device        string `json:"device"`
	Language      string `json:"language"`
	Duration      int    `json:"duration_seconds"`
	Paste         bool   `json:"paste"`
	BatchSize     int    `json:"batch_size"`
	AudioCodec    string `json:"audio_codec"`
	PostProcess   bool   `json:"post_process"`
}

type App struct {
	cfg Config
}

const (
	autoSampleRate     = 16000
	autoChannels       = 1
	autoBytesPerSample = 2
	autoFrameMS        = 20
)

type AutoListenOptions struct {
	Device          string
	NoPaste         bool
	Keep            bool
	Once            bool
	StartMS         int
	SilenceMS       int
	MinSegmentMS    int
	MaxSegmentMS    int
	PreRollMS       int
	MaxPending      int
	ListenSeconds   int
	EnergyThreshold float64
}

type listenState string

const (
	stateIdle     listenState = "idle"
	stateArming   listenState = "arming"
	stateSpeaking listenState = "speaking"
	stateHolding  listenState = "holding"
)

type pcmRing struct {
	buf []byte
	max int
}

func newPCMRing(max int) *pcmRing {
	return &pcmRing{max: max}
}

func (r *pcmRing) Push(b []byte) {
	if r.max <= 0 {
		return
	}
	r.buf = append(r.buf, b...)
	if len(r.buf) > r.max {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.max:]...)
	}
}

func (r *pcmRing) Bytes() []byte {
	return append([]byte(nil), r.buf...)
}

func (r *pcmRing) Reset() {
	r.buf = nil
}

type AutoSegmenter struct {
	opts           AutoListenOptions
	state          listenState
	pre            *pcmRing
	segment        []byte
	speechMS       int
	silenceMS      int
	segmentMS      int
	activeSpeechMS int
	shortDrops     int
}

func NewAutoSegmenter(opts AutoListenOptions) *AutoSegmenter {
	if opts.StartMS <= 0 {
		opts.StartMS = 180
	}
	if opts.SilenceMS <= 0 {
		opts.SilenceMS = 750
	}
	if opts.MinSegmentMS <= 0 {
		opts.MinSegmentMS = 800
	}
	if opts.MaxSegmentMS <= 0 {
		opts.MaxSegmentMS = 25000
	}
	if opts.PreRollMS < 0 {
		opts.PreRollMS = 0
	}
	preBytes := autoBytesPerMS() * opts.PreRollMS
	return &AutoSegmenter{opts: opts, state: stateIdle, pre: newPCMRing(preBytes)}
}

func autoBytesPerMS() int {
	return autoSampleRate * autoChannels * autoBytesPerSample / 1000
}

func (s *AutoSegmenter) ProcessFrame(frame []byte, speech bool) ([][]byte, []string) {
	var segments [][]byte
	var events []string
	s.pre.Push(frame)

	switch s.state {
	case stateIdle:
		s.segment = nil
		s.segmentMS = 0
		s.silenceMS = 0
		if speech {
			s.speechMS = autoFrameMS
			s.state = stateArming
			events = append(events, "arming")
		} else {
			s.speechMS = 0
		}

	case stateArming:
		if speech {
			s.speechMS += autoFrameMS
			if s.speechMS >= s.opts.StartMS {
				s.state = stateSpeaking
				s.segment = s.pre.Bytes()
				s.segmentMS = len(s.segment) / autoBytesPerMS()
				s.activeSpeechMS = s.speechMS
				s.silenceMS = 0
				events = append(events, "speech_start")
			}
		} else {
			s.speechMS = 0
			s.state = stateIdle
			events = append(events, "arming_cancel")
		}

	case stateSpeaking:
		s.segment = append(s.segment, frame...)
		s.segmentMS += autoFrameMS
		if speech {
			s.silenceMS = 0
			s.activeSpeechMS += autoFrameMS
		} else {
			s.silenceMS = autoFrameMS
			s.state = stateHolding
			events = append(events, "holding")
		}
		if s.segmentMS >= s.opts.MaxSegmentMS {
			if seg, ok := s.finalize(); ok {
				segments = append(segments, seg)
				events = append(events, "finalize_max")
			}
		}

	case stateHolding:
		s.segment = append(s.segment, frame...)
		s.segmentMS += autoFrameMS
		if speech {
			s.silenceMS = 0
			s.activeSpeechMS += autoFrameMS
			s.state = stateSpeaking
			events = append(events, "speech_resume")
		} else {
			s.silenceMS += autoFrameMS
			if s.silenceMS >= s.opts.SilenceMS {
				if seg, ok := s.finalize(); ok {
					segments = append(segments, seg)
					events = append(events, "finalize_silence")
				} else {
					events = append(events, "drop_short")
				}
			}
		}
	}

	return segments, events
}

func (s *AutoSegmenter) finalize() ([]byte, bool) {
	seg := append([]byte(nil), s.segment...)
	ok := s.activeSpeechMS >= s.opts.MinSegmentMS && len(seg) > 0
	if !ok {
		s.shortDrops++
	}
	s.state = stateIdle
	s.segment = nil
	s.segmentMS = 0
	s.speechMS = 0
	s.activeSpeechMS = 0
	s.silenceMS = 0
	s.pre.Reset()
	return seg, ok
}

func defaultConfig() Config {
	return Config{
		APIURL:        "http://127.0.0.1:19000",
		SSHHost:       "",
		LocalPort:     19000,
		SSHRemoteHost: "127.0.0.1",
		SSHRemotePort: 0,
		Device:        "0",
		Language:      "auto",
		Duration:      8,
		Paste:         true,
		BatchSize:     5,
		AudioCodec:    "mp3",
		PostProcess:   true,
	}
}

func configPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "mason-voice-input", "config.json")
}

func loadConfig() Config {
	cfg := defaultConfig()
	b, err := os.ReadFile(configPath())
	if err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	return cfg
}

func saveConfig(cfg Config) error {
	p := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return os.WriteFile(p, append(b, '\n'), 0644)
}

func ensureDefaultPath() {
	cur := os.Getenv("PATH")
	extra := []string{"/usr/local/bin", "/opt/homebrew/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	parts := map[string]bool{}
	for _, p := range strings.Split(cur, ":") {
		if p != "" {
			parts[p] = true
		}
	}
	for _, p := range extra {
		if !parts[p] {
			if cur == "" {
				cur = p
			} else {
				cur += ":" + p
			}
		}
	}
	_ = os.Setenv("PATH", cur)
}

func usage() {
	fmt.Println(`MasonVoiceInput - macOS 轻量语音输入（本机录音 -> 语音转文字 HTTP API -> 粘贴到当前应用）

用法:
  mason-voice-input setup [--device 2] [--duration 8]
  mason-voice-input list-devices
  mason-voice-input record-once [--duration 8] [--device 2] [--no-paste]
  mason-voice-input listen-auto [--device 2] [--silence-ms 750] [--max-segment-ms 25000]
  mason-voice-input transcribe-file /path/to/audio.mp3 [--paste]
  mason-voice-input doctor
  mason-voice-input config

后端要求:
  需要一个兼容 POST /upload 的 语音转文字 HTTP API，默认地址 http://127.0.0.1:19000/upload

注意:
  - 首次录音需要 macOS 给 Terminal/iTerm 麦克风权限。
  - 自动粘贴需要给 Terminal/iTerm 辅助功能权限；无权限时仍会把文字写入剪贴板。`)
}

func main() {
	ensureDefaultPath()
	if len(os.Args) < 2 {
		usage()
		return
	}
	cfg := loadConfig()
	app := App{cfg: cfg}
	var err error
	switch os.Args[1] {
	case "setup":
		err = app.cmdSetup(os.Args[2:])
	case "list-devices":
		err = app.cmdListDevices()
	case "record-once":
		err = app.cmdRecordOnce(os.Args[2:])
	case "listen-auto":
		err = app.cmdListenAuto(os.Args[2:])
	case "transcribe-file":
		err = app.cmdTranscribeFile(os.Args[2:])
	case "doctor":
		err = app.cmdDoctor()
	case "config":
		b, _ := json.MarshalIndent(cfg, "", "  ")
		fmt.Println(string(b))
		fmt.Println("config_path=" + configPath())
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		err = fmt.Errorf("未知命令: %s", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func (a App) cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	device := fs.String("device", a.cfg.Device, "ffmpeg avfoundation 音频设备序号")
	duration := fs.Int("duration", a.cfg.Duration, "默认录音秒数")
	apiURL := fs.String("api-url", a.cfg.APIURL, "兼容语音转文字 HTTP API base URL")
	sshHost := fs.String("ssh-host", a.cfg.SSHHost, "可选：SSH host alias，用于自动建立本地端口转发")
	localPort := fs.Int("local-port", a.cfg.LocalPort, "本地 SSH 隧道端口")
	sshRemoteHost := fs.String("ssh-remote-host", a.cfg.SSHRemoteHost, "SSH 隧道远端目标 host")
	sshRemotePort := fs.Int("ssh-remote-port", a.cfg.SSHRemotePort, "SSH 隧道远端目标端口")
	_ = fs.Parse(args)
	cfg := a.cfg
	cfg.Device = *device
	cfg.Duration = *duration
	cfg.APIURL = strings.TrimRight(*apiURL, "/")
	cfg.SSHHost = *sshHost
	cfg.LocalPort = *localPort
	cfg.SSHRemoteHost = *sshRemoteHost
	cfg.SSHRemotePort = *sshRemotePort
	if err := saveConfig(cfg); err != nil {
		return err
	}
	fmt.Println("已写入配置:", configPath())
	return App{cfg: cfg}.cmdDoctor()
}

func (a App) cmdListDevices() error {
	cmd := exec.Command("ffmpeg", "-hide_banner", "-f", "avfoundation", "-list_devices", "true", "-i", "")
	out, err := cmd.CombinedOutput()
	fmt.Print(string(out))
	if err == nil {
		return nil
	}
	// ffmpeg list devices normally exits non-zero; treat as success if output contains audio devices.
	if strings.Contains(string(out), "AVFoundation audio devices") {
		return nil
	}
	return err
}

func (a App) cmdDoctor() error {
	checks := []string{"ffmpeg", "ffprobe", "ssh", "pbcopy"}
	for _, c := range checks {
		if _, err := exec.LookPath(c); err != nil {
			return fmt.Errorf("缺少依赖 %s", c)
		}
		fmt.Println("依赖 OK:", c)
	}
	if _, err := exec.LookPath("cliclick"); err != nil {
		fmt.Println("提示: 未找到 cliclick，自动粘贴将降级为只写剪贴板")
	} else {
		fmt.Println("依赖 OK: cliclick")
	}
	if err := a.ensureTunnel(); err != nil {
		return err
	}
	fmt.Println("语音转文字 API OK:", a.cfg.APIURL)
	return nil
}

func (a App) cmdRecordOnce(args []string) error {
	fs := flag.NewFlagSet("record-once", flag.ExitOnError)
	duration := fs.Int("duration", a.cfg.Duration, "录音秒数")
	device := fs.String("device", a.cfg.Device, "ffmpeg avfoundation 音频设备序号")
	noPaste := fs.Bool("no-paste", false, "只输出和写剪贴板，不自动粘贴")
	keep := fs.Bool("keep", false, "保留临时音频文件")
	_ = fs.Parse(args)

	if err := a.ensureTunnel(); err != nil {
		return err
	}
	tmpDir := filepath.Join(os.TempDir(), "mason-voice-input")
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return err
	}
	audio := filepath.Join(tmpDir, fmt.Sprintf("dictation-%d.mp3", time.Now().UnixNano()))
	defer func() {
		if !*keep {
			_ = os.Remove(audio)
		}
	}()
	fmt.Printf("开始录音: device=%s duration=%ds\n", *device, *duration)
	if err := recordAudio(audio, *device, *duration); err != nil {
		return err
	}
	text, err := a.transcribeUpload(audio)
	if err != nil {
		return err
	}
	text = normalizeTranscript(text, a.cfg.PostProcess)
	if text == "" {
		return errors.New("转写结果为空")
	}
	fmt.Println("--- transcript ---")
	fmt.Println(text)
	if err := writeClipboard(text); err != nil {
		return err
	}
	if !*noPaste && a.cfg.Paste {
		if err := pasteClipboard(); err != nil {
			fmt.Println("提示: 自动粘贴失败，已写入剪贴板:", err)
		} else {
			fmt.Println("已粘贴到当前应用")
		}
	} else {
		fmt.Println("已写入剪贴板，未自动粘贴")
	}
	return nil
}

func (a App) cmdListenAuto(args []string) error {
	fs := flag.NewFlagSet("listen-auto", flag.ExitOnError)
	device := fs.String("device", a.cfg.Device, "ffmpeg avfoundation 音频设备序号")
	noPaste := fs.Bool("no-paste", false, "只输出和写剪贴板，不自动粘贴")
	keep := fs.Bool("keep", false, "保留切分后的临时 wav 文件")
	once := fs.Bool("once", false, "识别并处理第一个有效片段后自动退出")
	startMS := fs.Int("start-ms", 180, "连续有声达到该毫秒数后确认开始说话")
	silenceMS := fs.Int("silence-ms", 750, "连续静音达到该毫秒数后封句上传")
	minSegmentMS := fs.Int("min-segment-ms", 800, "短于该毫秒数的片段丢弃")
	maxSegmentMS := fs.Int("max-segment-ms", 25000, "单段最长毫秒数，超过后强制切分")
	preRollMS := fs.Int("pre-roll-ms", 300, "说话开始前保留的回溯音频毫秒数")
	maxPending := fs.Int("max-pending", 2, "最多允许排队上传的片段数")
	listenSeconds := fs.Int("listen-seconds", 0, "监听总秒数；0 表示一直监听直到 Ctrl+C")
	energyThreshold := fs.Float64("energy-threshold", 0.018, "RMS 能量阈值；环境噪声大时调高")
	_ = fs.Parse(args)

	if err := a.ensureTunnel(); err != nil {
		return err
	}
	opts := AutoListenOptions{
		Device:          *device,
		NoPaste:         *noPaste,
		Keep:            *keep,
		Once:            *once,
		StartMS:         *startMS,
		SilenceMS:       *silenceMS,
		MinSegmentMS:    *minSegmentMS,
		MaxSegmentMS:    *maxSegmentMS,
		PreRollMS:       *preRollMS,
		MaxPending:      *maxPending,
		ListenSeconds:   *listenSeconds,
		EnergyThreshold: *energyThreshold,
	}
	return a.runListenAuto(opts)
}

func (a App) runListenAuto(opts AutoListenOptions) error {
	if opts.MaxPending <= 0 {
		opts.MaxPending = 2
	}
	if opts.EnergyThreshold <= 0 {
		opts.EnergyThreshold = 0.018
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	if opts.ListenSeconds > 0 {
		var timeoutCancel context.CancelFunc
		ctx, timeoutCancel = context.WithTimeout(ctx, time.Duration(opts.ListenSeconds)*time.Second)
		defer timeoutCancel()
	}

	tmpDir := filepath.Join(os.TempDir(), "mason-voice-input")
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return err
	}

	frameCh := make(chan []byte, 64)
	errCh := make(chan error, 2)
	segmentCh := make(chan []byte, opts.MaxPending)
	resultCh := make(chan string, opts.MaxPending)

	cmd, err := startPCMRecorder(ctx, opts.Device, frameCh, errCh)
	if err != nil {
		return err
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	go a.uploadSegments(ctx, tmpDir, opts, segmentCh, resultCh)
	go a.consumeTranscripts(ctx, cancel, opts, resultCh)

	seg := NewAutoSegmenter(opts)
	fmt.Printf("自动监听开始: device=%s silence=%dms max=%dms threshold=%.4f；按 Ctrl+C 结束\n", opts.Device, opts.SilenceMS, opts.MaxSegmentMS, opts.EnergyThreshold)
	frameCount := 0
	lastStatus := time.Now()
	for {
		select {
		case <-ctx.Done():
			fmt.Println("自动监听结束")
			return nil
		case err := <-errCh:
			if err != nil && ctx.Err() == nil {
				return err
			}
		case frame, ok := <-frameCh:
			if !ok {
				return nil
			}
			frameCount++
			rms := pcmRMS(frame)
			speech := rms >= opts.EnergyThreshold
			segments, events := seg.ProcessFrame(frame, speech)
			for _, ev := range events {
				if ev == "speech_start" || ev == "finalize_silence" || ev == "finalize_max" || ev == "drop_short" {
					fmt.Printf("状态: %s rms=%.4f\n", ev, rms)
				}
			}
			for _, segment := range segments {
				select {
				case segmentCh <- segment:
					fmt.Printf("已切分片段: %.2fs，等待上传\n", float64(len(segment))/float64(autoBytesPerMS())/1000.0)
				default:
					fmt.Println("提示: 上传队列已满，丢弃当前片段以保持录音不中断")
				}
			}
			if time.Since(lastStatus) > 5*time.Second {
				fmt.Printf("监听中: frames=%d state=%s rms=%.4f\n", frameCount, seg.state, rms)
				lastStatus = time.Now()
			}
		}
	}
}

func startPCMRecorder(ctx context.Context, device string, frameCh chan<- []byte, errCh chan<- error) (*exec.Cmd, error) {
	input := ":" + device
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "avfoundation", "-i", input, "-vn", "-ac", "1", "-ar", strconv.Itoa(autoSampleRate), "-f", "s16le", "-"}
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 ffmpeg 监听失败: %w", err)
	}
	go func() {
		defer close(frameCh)
		frameBytes := autoBytesPerMS() * autoFrameMS
		buf := make([]byte, frameBytes)
		for {
			_, err := io.ReadFull(stdout, buf)
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return
				}
				errCh <- fmt.Errorf("读取麦克风 PCM 失败: %w", err)
				return
			}
			frame := append([]byte(nil), buf...)
			select {
			case frameCh <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil {
			errCh <- fmt.Errorf("ffmpeg 监听退出: %v\n%s", err, strings.TrimSpace(stderr.String()))
		}
	}()
	return cmd, nil
}

func pcmRMS(frame []byte) float64 {
	if len(frame) < 2 {
		return 0
	}
	var sum float64
	count := len(frame) / 2
	for i := 0; i+1 < len(frame); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(frame[i : i+2]))
		v := float64(sample) / 32768.0
		sum += v * v
	}
	return math.Sqrt(sum / float64(count))
}

func (a App) uploadSegments(ctx context.Context, tmpDir string, opts AutoListenOptions, segmentCh <-chan []byte, resultCh chan<- string) {
	idx := 0
	for {
		select {
		case <-ctx.Done():
			return
		case segment := <-segmentCh:
			idx++
			path := filepath.Join(tmpDir, fmt.Sprintf("auto-segment-%d-%d.wav", time.Now().UnixNano(), idx))
			if err := writePCMAsWAV(path, segment, autoSampleRate); err != nil {
				fmt.Println("错误: 写入切片失败:", err)
				continue
			}
			fmt.Printf("上传片段 #%d: %.2fs\n", idx, float64(len(segment))/float64(autoBytesPerMS())/1000.0)
			text, err := a.transcribeUpload(path)
			if !opts.Keep {
				_ = os.Remove(path)
			}
			if err != nil {
				fmt.Println("错误: 自动转写失败:", err)
				continue
			}
			text = normalizeTranscript(text, a.cfg.PostProcess)
			if strings.TrimSpace(text) == "" {
				fmt.Println("提示: 自动转写结果为空，跳过")
				continue
			}
			select {
			case resultCh <- text:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (a App) consumeTranscripts(ctx context.Context, cancel context.CancelFunc, opts AutoListenOptions, resultCh <-chan string) {
	for {
		select {
		case <-ctx.Done():
			return
		case text := <-resultCh:
			fmt.Println("--- transcript ---")
			fmt.Println(text)
			if err := writeClipboard(text); err != nil {
				fmt.Println("错误: 写入剪贴板失败:", err)
				continue
			}
			if !opts.NoPaste && a.cfg.Paste {
				if err := pasteClipboard(); err != nil {
					fmt.Println("提示: 自动粘贴失败，已写入剪贴板:", err)
				} else {
					fmt.Println("已粘贴到当前应用")
				}
			} else {
				fmt.Println("已写入剪贴板，未自动粘贴")
			}
			if opts.Once {
				cancel()
				return
			}
		}
	}
}

func writePCMAsWAV(path string, pcm []byte, sampleRate int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dataSize := uint32(len(pcm))
	byteRate := uint32(sampleRate * autoChannels * autoBytesPerSample)
	blockAlign := uint16(autoChannels * autoBytesPerSample)
	bitsPerSample := uint16(16)
	if _, err := f.Write([]byte("RIFF")); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, uint32(36)+dataSize); err != nil {
		return err
	}
	if _, err := f.Write([]byte("WAVE")); err != nil {
		return err
	}
	if _, err := f.Write([]byte("fmt ")); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, uint32(16)); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, uint16(1)); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, uint16(autoChannels)); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, uint32(sampleRate)); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, byteRate); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, blockAlign); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, bitsPerSample); err != nil {
		return err
	}
	if _, err := f.Write([]byte("data")); err != nil {
		return err
	}
	if err := binary.Write(f, binary.LittleEndian, dataSize); err != nil {
		return err
	}
	_, err = f.Write(pcm)
	return err
}

func (a App) cmdTranscribeFile(args []string) error {
	fs := flag.NewFlagSet("transcribe-file", flag.ExitOnError)
	paste := fs.Bool("paste", false, "转写后写入剪贴板并粘贴")
	clip := fs.Bool("clip", true, "转写后写入剪贴板")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New("缺少音频文件路径")
	}
	path := fs.Arg(0)
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return fmt.Errorf("音频文件不可用: %s", path)
	}
	if err := a.ensureTunnel(); err != nil {
		return err
	}
	text, err := a.transcribeUpload(path)
	if err != nil {
		return err
	}
	text = normalizeTranscript(text, a.cfg.PostProcess)
	if text == "" {
		return errors.New("转写结果为空")
	}
	fmt.Println(text)
	if *clip || *paste {
		if err := writeClipboard(text); err != nil {
			return err
		}
	}
	if *paste {
		if err := pasteClipboard(); err != nil {
			return err
		}
	}
	return nil
}

func recordAudio(out, device string, duration int) error {
	input := ":" + device
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(duration+8)*time.Second)
	defer cancel()
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-f", "avfoundation", "-i", input, "-t", strconv.Itoa(duration), "-vn", "-ac", "1", "-ar", "16000", "-b:a", "48k", out}
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	outb, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return errors.New("录音超时")
	}
	if err != nil {
		return fmt.Errorf("ffmpeg 录音失败: %v\n%s", err, string(outb))
	}
	st, err := os.Stat(out)
	if err != nil || st.Size() == 0 {
		return errors.New("录音文件为空")
	}
	return nil
}

func (a App) ensureTunnel() error {
	if a.healthOK(800 * time.Millisecond) {
		return nil
	}
	if a.cfg.SSHHost == "" {
		return fmt.Errorf("API 不可达且未配置 ssh_host: %s", a.cfg.APIURL)
	}
	port := a.cfg.LocalPort
	if port == 0 {
		port = 19000
	}
	remoteHost := a.cfg.SSHRemoteHost
	if strings.TrimSpace(remoteHost) == "" {
		remoteHost = "127.0.0.1"
	}
	remotePort := a.cfg.SSHRemotePort
	if remotePort == 0 {
		return fmt.Errorf("已配置 ssh_host，但未配置 ssh_remote_port；请设置远程 Whisper 服务端口")
	}
	// Avoid duplicate tunnel if port already listens but API not healthy; still try once.
	args := []string{"-f", "-N", "-L", fmt.Sprintf("%d:%s:%d", port, remoteHost, remotePort), a.cfg.SSHHost}
	cmd := exec.Command("ssh", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		// If bind already exists, health may become OK via existing tunnel. Check before failing.
		if !a.healthOK(2 * time.Second) {
			return fmt.Errorf("启动 SSH 隧道失败: %v\n%s", err, string(out))
		}
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if a.healthOK(800 * time.Millisecond) {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("语音转文字 API 未就绪: %s", a.cfg.APIURL)
}

func (a App) healthOK(timeout time.Duration) bool {
	client := http.Client{Timeout: timeout}
	resp, err := client.Get(strings.TrimRight(a.cfg.APIURL, "/") + "/")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 500
}

func (a App) transcribeUpload(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(fw, f); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	baseURL := strings.TrimRight(a.cfg.APIURL, "/") + "/upload?task=transcribe&batch_size=" + strconv.Itoa(a.cfg.BatchSize) + "&timestamp=chunk&diarise_audio=false"
	url := baseURL
	if strings.TrimSpace(a.cfg.Language) != "" && strings.ToLower(strings.TrimSpace(a.cfg.Language)) != "auto" {
		url += "&language=" + strings.TrimSpace(a.cfg.Language)
	}
	req, err := http.NewRequest("POST", url, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	client := http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("转写 HTTP %d: %s", resp.StatusCode, truncate(string(b), 800))
	}
	return extractText(b)
}

func extractText(b []byte) (string, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", fmt.Errorf("响应不是 JSON: %v; %s", err, truncate(string(b), 500))
	}
	candidates := [][]string{{"output", "text"}, {"text"}, {"result", "text"}, {"data", "text"}}
	for _, p := range candidates {
		if s, ok := getString(v, p); ok && strings.TrimSpace(s) != "" {
			return s, nil
		}
	}
	pretty, _ := json.MarshalIndent(v, "", "  ")
	return "", fmt.Errorf("未在响应中找到 text 字段: %s", truncate(string(pretty), 1200))
}

func getString(v any, path []string) (string, bool) {
	cur := v
	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur, ok = m[k]
		if !ok {
			return "", false
		}
	}
	s, ok := cur.(string)
	return s, ok
}

func normalizeTranscript(text string, enabled bool) string {
	text = strings.TrimSpace(text)
	if !enabled || text == "" {
		return text
	}
	text = strings.ReplaceAll(text, "，，", "，")
	text = strings.ReplaceAll(text, "。。", "。")
	text = strings.ReplaceAll(text, "！！", "！")
	text = strings.ReplaceAll(text, "？？", "？")
	text = strings.Join(strings.Fields(text), " ")
	text = dedupeRepeatedRunes(text, 2, 18)
	text = dedupeRepeatedSentences(text)
	return strings.TrimSpace(text)
}

func dedupeRepeatedRunes(s string, minLen, maxLen int) string {
	r := []rune(s)
	if len(r) == 0 {
		return s
	}
	out := make([]rune, 0, len(r))
	for i := 0; i < len(r); {
		removed := false
		for l := maxLen; l >= minLen; l-- {
			if i+2*l <= len(r) && sameRunes(r[i:i+l], r[i+l:i+2*l]) {
				out = append(out, r[i:i+l]...)
				i += 2 * l
				// Collapse more than two repeats: A A A -> A
				for i+l <= len(r) && sameRunes(out[len(out)-l:], r[i:i+l]) {
					i += l
				}
				removed = true
				break
			}
		}
		if !removed {
			out = append(out, r[i])
			i++
		}
	}
	return string(out)
}

func sameRunes(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func dedupeRepeatedSentences(s string) string {
	seps := "。！？!?\n"
	var parts []string
	var buf []rune
	for _, ch := range []rune(s) {
		buf = append(buf, ch)
		if strings.ContainsRune(seps, ch) {
			parts = append(parts, strings.TrimSpace(string(buf)))
			buf = nil
		}
	}
	if len(buf) > 0 {
		parts = append(parts, strings.TrimSpace(string(buf)))
	}
	out := make([]string, 0, len(parts))
	prev := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		key := strings.Trim(part, " ，。！？!?\t\n")
		if key == prev && key != "" {
			continue
		}
		out = append(out, part)
		prev = key
	}
	return strings.Join(out, "")
}

func writeClipboard(text string) error {
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

func pasteClipboard() error {
	if _, err := exec.LookPath("cliclick"); err == nil {
		cmd := exec.Command("cliclick", "kd:cmd", "t:v", "ku:cmd")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("cliclick: %v %s", err, string(out))
		}
		return nil
	}
	script := `tell application "System Events" to keystroke "v" using command down`
	cmd := exec.Command("osascript", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("osascript: %v %s", err, string(out))
	}
	return nil
}

func truncate(s string, n int) string {
	s = regexp.MustCompile(`\s+`).ReplaceAllString(s, " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
