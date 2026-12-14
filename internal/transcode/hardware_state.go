package transcode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// hardwareState is an immutable snapshot of detected FFmpeg tools, build
// features, and hardware encoder selection. Manager swaps it atomically so
// live playback sessions keep the state they started with while new sessions
// and status endpoints immediately observe re-detected hardware.
type hardwareState struct {
	ffmpeg                  string
	ffprobe                 string
	doviTool                string
	version                 string
	hw                      core.HWAccel
	reason                  string
	detectErr               string
	feat                    features
	vaapiSpeed              *vaapiSpeedCache
	videoEncoderUnavailable bool
}

var emptyHardwareState = &hardwareState{
	hw: core.HWAccel{Name: AccelNone},
}

func (m *Manager) hardware() *hardwareState {
	if m == nil {
		return emptyHardwareState
	}
	if st := m.state.Load(); st != nil {
		return st
	}
	return emptyHardwareState
}

func (st *hardwareState) close() {
	st.closeExcept()
}

// closeExcept shuts down background caches owned by st unless they are still
// shared with one of keep (for example, after failedLiveDetectionState carries
// forward the previous caches onto a new snapshot).
func (st *hardwareState) closeExcept(keep ...*hardwareState) {
	if st == nil {
		return
	}
	closeSpeed := st.vaapiSpeed != nil
	decodeCache, closeDecode := st.feat.decode.(*decodeProbeCache)
	for _, k := range keep {
		if k == nil {
			continue
		}
		if closeSpeed && k.vaapiSpeed == st.vaapiSpeed {
			closeSpeed = false
		}
		if closeDecode {
			if kDecode, ok := k.feat.decode.(*decodeProbeCache); ok && kDecode == decodeCache {
				closeDecode = false
			}
		}
	}
	var wg sync.WaitGroup
	if closeSpeed {
		wg.Go(st.vaapiSpeed.close)
	}
	if closeDecode {
		wg.Go(decodeCache.close)
	}
	wg.Wait()
}

func normalizeHWAccelMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "":
		return "auto"
	case "cpu", "software":
		return AccelNone
	default:
		return mode
	}
}

func hwConfigChanged(prev, next config.Transcode) bool {
	return normalizeHWAccelMode(prev.HWAccel) != normalizeHWAccelMode(next.HWAccel) ||
		strings.TrimSpace(prev.VAAPIDevice) != strings.TrimSpace(next.VAAPIDevice) ||
		strings.TrimSpace(prev.FFmpegPath) != strings.TrimSpace(next.FFmpegPath) ||
		strings.TrimSpace(prev.FFprobePath) != strings.TrimSpace(next.FFprobePath) ||
		prev.VideoEncodeBlocked() != next.VideoEncodeBlocked()
}

// hwDetectWorker serializes background hardware re-detection triggered by
// UpdateConfig or RetestHardware. Newer requests cancel any in-flight probe;
// no locks are held across FFmpeg invocations.
type hwDetectWorker struct {
	done             chan struct{}
	ctx              context.Context
	cancel           context.CancelFunc
	wake             chan struct{}
	attempt          context.CancelFunc
	epoch            uint64
	doneEpoch        uint64
	forceDecodeEpoch uint64
}

func (m *Manager) startHWDetectWorker() {
	ctx, cancel := context.WithCancel(context.Background())
	w := &hwDetectWorker{
		done:   make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
		wake:   make(chan struct{}, 1),
	}
	m.hwDetect = w
	m.wg.Add(1)
	go m.runHWDetect(w)
}

func (m *Manager) scheduleHWDetectLocked(forceDecode bool) bool {
	if m.closed || m.hwDetect == nil {
		return false
	}
	w := m.hwDetect
	w.epoch++
	if forceDecode {
		w.forceDecodeEpoch = w.epoch
	}
	m.detecting.Store(true)
	if w.attempt != nil {
		w.attempt()
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
	return true
}

func (m *Manager) runHWDetect(w *hwDetectWorker) {
	defer m.wg.Done()
	defer close(w.done)
	for {
		select {
		case <-w.ctx.Done():
			m.detecting.Store(false)
			return
		case <-w.wake:
		}
		m.mu.Lock()
		if m.closed {
			m.detecting.Store(false)
			m.mu.Unlock()
			return
		}
		if w.doneEpoch == w.epoch {
			m.detecting.Store(false)
			m.mu.Unlock()
			continue
		}
		cfg := m.cfg
		epoch := w.epoch
		forceDecode := w.doneEpoch < w.forceDecodeEpoch
		ctx, cancel := context.WithTimeout(w.ctx, 2*time.Minute)
		w.attempt = cancel
		m.mu.Unlock()

		prev := m.hardware()
		next, err := m.detectHardware(ctx, cfg, prev, false, forceDecode)
		canceled := ctx.Err() != nil
		cancel()
		if err != nil || next == nil || canceled {
			if next != nil && next != prev {
				next.closeExcept(prev)
			}
			notify := false
			m.mu.Lock()
			if m.closed || epoch == w.epoch {
				if !m.closed {
					w.doneEpoch = epoch
					notify = true
				}
				w.attempt = nil
				m.detecting.Store(false)
			}
			m.mu.Unlock()
			if notify && m.opts.onChange != nil {
				m.opts.onChange()
			}
			continue
		}

		var toClose []*hardwareState
		var liveSDRCtx context.Context
		published := false
		m.mu.Lock()
		if !m.closed && epoch == w.epoch {
			w.doneEpoch = epoch
			w.attempt = nil
			old := m.state.Swap(next)
			liveSDRCtx = m.liveSDRCtx
			m.detecting.Store(false)
			if next.detectErr == "" {
				m.graphErr = ""
			}
			if old != nil && old != emptyHardwareState && old != next {
				if m.sessionsIdleLocked() {
					toClose = append(append(toClose, m.retired...), old)
					m.retired = nil
				} else {
					m.retired = append(m.retired, old)
				}
			}
			published = true
		}
		m.mu.Unlock()

		if !published {
			if next != prev {
				next.closeExcept(prev)
			}
			continue
		}

		if previews := m.seekPreviews.Load(); previews != nil && next.ffmpeg != "" {
			previews.SetFFmpeg(next.ffmpeg)
		}
		for _, old := range toClose {
			old.closeExcept(next)
		}
		m.primeHardwareDecode(next, prev, cfg, forceDecode)
		m.prepareLiveSDR(next, liveSDRCtx)
		if m.opts.onChange != nil {
			m.opts.onChange()
		}
	}
}

func (m *Manager) sessionsIdleLocked() bool {
	return len(m.sessions) == 0 && len(m.httpSessions) == 0 && len(m.encoders) == 0 && len(m.slotHolders) == 0 && m.encodingLocked("") == 0
}

func (m *Manager) closeRetiredHardwareIfIdle() {
	m.mu.Lock()
	if len(m.retired) == 0 || !m.sessionsIdleLocked() {
		m.mu.Unlock()
		return
	}
	cur := m.hardware()
	toClose := m.retired
	m.retired = nil
	m.mu.Unlock()
	for _, st := range toClose {
		st.closeExcept(cur)
	}
}

func (m *Manager) primeHardwareDecode(st, prev *hardwareState, cfg config.Transcode, forceDecode bool) {
	if st == nil || cfg.VideoEncodeBlocked() {
		return
	}
	decode, ok := st.feat.decode.(*decodeProbeCache)
	if !ok {
		return
	}
	if forceDecode {
		switch st.hw.Name {
		case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
			keys := []decodeKey{sourceDecodeKey(st.hw, &main10DecodeSample)}
			if prev != nil {
				if prevCache, ok := prev.feat.decode.(*decodeProbeCache); ok {
					keys = append(keys, prevCache.knownDecodeKeys(st.hw)...)
				}
			}
			decode.enqueueForce(keys...)
		}
		return
	}
	if m.opts.capabilityVersion != "" && (st.hw.Name == AccelQSV || st.hw.Name == AccelVAAPI) {
		decode.supports(st.hw, &main10DecodeSample)
	}
}

func (m *Manager) failedLiveDetectionState(prev *hardwareState, err error) *hardwareState {
	msg := fmt.Sprintf("Configured FFmpeg path could not be used: %v", err)
	m.log.Warn("hardware re-detection failed; keeping previous FFmpeg state", "err", err)
	if prev == nil {
		return &hardwareState{
			hw:        core.HWAccel{Name: AccelNone},
			reason:    msg,
			detectErr: msg,
		}
	}
	cp := *prev
	cp.detectErr = msg
	if cp.hw.Name == "" || cp.hw.Name == AccelNone {
		cp.reason = msg
	}
	return &cp
}

func (m *Manager) detectHardware(ctx context.Context, cfg config.Transcode, prev *hardwareState, initial, forceDecode bool) (*hardwareState, error) {
	f := defaultFinder()
	if m.opts.finder != nil {
		f = *m.opts.finder
	}
	ffmpeg, ffprobe, err := f.discover(cfg.FFmpegPath, cfg.FFprobePath)
	if err != nil {
		if initial {
			return nil, err
		}
		return m.failedLiveDetectionState(prev, err), nil
	}
	version, err := toolVersion(ctx, m.runner, ffmpeg)
	if err != nil {
		if initial || ctx.Err() != nil {
			return nil, err
		}
		return m.failedLiveDetectionState(prev, err), nil
	}
	feat, err := probeFeatures(ctx, m.runner, ffmpeg, !cfg.VideoEncodeBlocked())
	if err != nil {
		if initial || ctx.Err() != nil {
			return nil, err
		}
		return m.failedLiveDetectionState(prev, err), nil
	}
	feat.goos = f.goos
	// FFmpeg build identity: detects the patched segment-clock encoder, independent of client frontend.
	feat.jellyfinSegmentClock = strings.Contains(strings.ToLower(version), "jellyfin")
	if !feat.hasEncoder("libx264") {
		m.log.Warn("ffmpeg has no libx264; CPU transcoding unavailable", "ffmpeg", ffmpeg)
	}
	mode := cfg.HWAccel
	if !m.opts.detectHW {
		mode = AccelNone
	}
	statDev := m.opts.statDevice
	if statDev == nil {
		statDev = deviceExists
	}
	detector := hwDetector{
		runner:        m.runner,
		ffmpeg:        ffmpeg,
		goos:          f.goos,
		log:           m.log,
		statDevice:    statDev,
		renderDevices: m.opts.renderDevices,
		vendor:        m.opts.gpuVendor,
	}
	hw := core.HWAccel{Name: AccelNone}
	reason := ""
	if !cfg.VideoEncodeBlocked() {
		hw, reason = detector.detectWithReason(ctx, mode, cfg.VAAPIDevice, feat)
	} else {
		reason = hardwareProbingSkipped
		if initial {
			m.rtx.mu.Lock()
			m.rtx.support = core.VideoEnhancementSupport{SetupState: "off", Backend: rtxBackend, Reason: hardwareProbingSkipped}
			m.rtx.mu.Unlock()
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	videoEncoderUnavailable := false
	if !cfg.VideoEncodeBlocked() && len(hw.Encoders) == 0 {
		videoEncoderUnavailable = !feat.hasEncoder("libx264")
		if !videoEncoderUnavailable {
			args := []string{"-hide_banner", "-nostdin", "-loglevel", "error",
				"-f", "lavfi", "-i", "color=size=64x64:rate=1", "-frames:v", "1",
				"-c:v", "libx264", "-threads", "1", "-f", "null", "-"}
			if err := detector.testRun(ctx, args); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				videoEncoderUnavailable = true
				m.log.Warn("CPU video encoder failed its startup check", "err", err)
			}
		}
	}

	if hw.Name == AccelNVENC {
		feat.cudaP010ToneMap = probeCUDAP010(ctx, detector, hw, feat)
		m.log.Info("CUDA P010 tone-map probe", "available", feat.cudaP010ToneMap)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if m.opts.runtimeDir == "" && !cfg.VideoEncodeBlocked() {
		m.detectRTX(ctx, f.goos, cfg.RTXVideo.ExecutablePath)
	}
	if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
		if initial {
			return nil, fmt.Errorf("transcode: temp dir: %w", err)
		}
		return m.failedLiveDetectionState(prev, err), nil
	}

	useDecodeCache := initial
	if !initial && prev != nil {
		_, useDecodeCache = prev.feat.decode.(*decodeProbeCache)
	}
	var decode *decodeProbeCache
	if useDecodeCache {
		decode = newDecodeProbeCache(m.runner, ffmpeg, ffprobe, m.tempDir, feat.encoders)
		decode.db, decode.log = m.opts.decodeDB, m.log
		decode.now, decode.goos = m.opts.now, f.goos
		decode.onChange = m.opts.onChange
		decode.node, decode.etherVersion = m.opts.capabilityNode, m.opts.capabilityVersion
		hwSnap := hw
		if m.opts.capabilityVersion != "" {
			decode.identity = func(ctx context.Context) string { return capabilityDeviceIdentity(ctx, m.runner, ffmpeg, hwSnap) }
		}
		if forceDecode {
			decode.retestAll = true
		}
		feat.decode = decode
		feat.qsvToneMap = &qsvToneMapCache{decode}
	} else if prev != nil {
		feat.decode = prev.feat.decode
	}

	if hw.Name == AccelVAAPI && !hw.NoGPUTonemap && feat.hwaccels["vulkan"] && feat.hasFilter("libplacebo") {
		feat.vaapiVulkan = vaapiVulkanStateFor(hw, m.log)
		detector.vaapiVulkan = feat.vaapiVulkan
	}
	if decode != nil {
		probeDetector := detector
		probeDetector.background = true
		feat.vaapiToneMap = newVAAPIToneMapper(decode, probeDetector, feat, hw, ffprobe, m.tempDir)
	}

	doviTool, _ := f.find("dovi_tool", "", filepath.Dir(ffmpeg))
	st := &hardwareState{
		doviTool:                doviTool,
		ffmpeg:                  ffmpeg,
		ffprobe:                 ffprobe,
		version:                 version,
		hw:                      hw,
		reason:                  reason,
		feat:                    feat,
		videoEncoderUnavailable: videoEncoderUnavailable,
	}
	if (hw.Name == AccelQSV && feat.hasEncoder("libx265")) || feat.vaapiToneMap != nil {
		st.feat.vaapiMeasured = hw.Name == AccelVAAPI
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
	}

	m.log.Info("ffmpeg features", "ffmpeg", ffmpeg, "version", version,
		"filters", featureLine(st.feat), "encoders", encoderLine(st.feat),
		"filtersProbed", st.feat.filtersProbed, "probe", probeState(st.feat))
	if notice := m.limitationFor(st, st.feat.vaapiToneMap != nil); notice != "" {
		m.log.Warn("transcoder limitation", "notice", notice)
	}
	m.log.Info("transcoder ready", "ffmpeg", ffmpeg, "ffprobe", ffprobe, "version", version,
		"hwaccel", hw.Name, "encoders", hw.Encoders, "tempDir", m.tempDir)

	return st, nil
}
