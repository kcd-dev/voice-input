package main

import "testing"

func silentFrame() []byte {
	return make([]byte, autoBytesPerMS()*autoFrameMS)
}

func feedFrames(s *AutoSegmenter, speech bool, ms int) int {
	count := 0
	frame := silentFrame()
	for i := 0; i < ms/autoFrameMS; i++ {
		segments, _ := s.ProcessFrame(frame, speech)
		count += len(segments)
	}
	return count
}

func testOpts() AutoListenOptions {
	return AutoListenOptions{
		StartMS:      180,
		SilenceMS:    750,
		MinSegmentMS: 800,
		MaxSegmentMS: 25000,
		PreRollMS:    300,
	}
}

func TestAutoSegmenterFinalizesAfterSilence(t *testing.T) {
	s := NewAutoSegmenter(testOpts())
	if got := feedFrames(s, true, 1200); got != 0 {
		t.Fatalf("说话阶段不应提前切段，got=%d", got)
	}
	if got := feedFrames(s, false, 800); got != 1 {
		t.Fatalf("静音超过阈值应切 1 段，got=%d", got)
	}
}

func TestAutoSegmenterDropsShortNoise(t *testing.T) {
	s := NewAutoSegmenter(testOpts())
	feedFrames(s, true, 200)
	if got := feedFrames(s, false, 800); got != 0 {
		t.Fatalf("过短噪声不应上传，got=%d", got)
	}
}

func TestAutoSegmenterKeepsShortPauseInSameSegment(t *testing.T) {
	s := NewAutoSegmenter(testOpts())
	feedFrames(s, true, 1200)
	if got := feedFrames(s, false, 400); got != 0 {
		t.Fatalf("短暂停顿不应切段，got=%d", got)
	}
	feedFrames(s, true, 1000)
	if got := feedFrames(s, false, 800); got != 1 {
		t.Fatalf("恢复说话后最终应只切 1 段，got=%d", got)
	}
}

func TestAutoSegmenterFinalizesAtMaxDuration(t *testing.T) {
	opts := testOpts()
	opts.MaxSegmentMS = 1000
	s := NewAutoSegmenter(opts)
	if got := feedFrames(s, true, 1400); got == 0 {
		t.Fatalf("超过最大时长应强制切段")
	}
}

func TestPCMRMS(t *testing.T) {
	if got := pcmRMS(silentFrame()); got != 0 {
		t.Fatalf("静音 RMS 应为 0，got=%f", got)
	}
}
