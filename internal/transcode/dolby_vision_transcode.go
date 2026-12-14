package transcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Encoded Dolby Vision 8.1 conversion reads the source RPUs from a second,
// video-copy FFmpeg process running on the same input and seek as the encoder.
// The sidecar's fMP4 fragments carry each RPU on the source presentation
// clock; each encoded output sample is matched by the presentation time from
// its own fMP4 fragment (tfdt + sample duration + composition offset - edit
// list shift). Timeline seeks, B-frame reorder and encoder speed differences
// therefore do not shift the metadata onto the wrong picture.
//
// The sidecar is limited to a bounded lead over the consumer so a long title
// does not read the source far ahead of the segments being served.

const (
	dvSidecarLead     = 60 * time.Second
	dvPTSMatchWindow  = 2 * time.Millisecond
	maxDVControlBytes = 64 << 20
)

type dvRPUEntry struct {
	pts int64
	nal []byte // NAL header (0x7c 0x01) + RPU payload
}

type dvRun struct {
	s   *Session
	r   *run
	log *slog.Logger

	proc   Process
	pipeR  *io.PipeReader
	stderr *tailWriter
	stopCh chan struct{}
	stop   atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	changed   chan struct{}
	rpus      []dvRPUEntry // sorted by presentation time (ns)
	lastPTS   int64
	consumed  int64
	startPTS  int64
	hasPTS    bool
	done      bool
	err       error
	closeOnce sync.Once
}

func newDVRun(s *Session, r *run, args []string, tool, ffmpeg string) *dvRun {
	d := &dvRun{
		s: s, r: r,
		log:     s.log.With("run", r.seq, "component", "dolby-vision"),
		stderr:  &tailWriter{},
		stopCh:  make(chan struct{}),
		changed: make(chan struct{}),
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	d.pipeR = pr
	proc, err := s.m.runner.Start(Command{Path: ffmpeg, Args: args, Dir: r.spec.Dir, Stdout: pw, Stderr: d.stderr})
	if err != nil {
		pw.Close()
		pr.Close()
		d.fail(fmt.Errorf("Dolby Vision metadata source: %w", err))
		return d
	}
	d.proc = proc
	go func() {
		<-proc.Done()
		pw.Close()
	}()
	go d.read(pr, tool)
	return d
}

func (d *dvRun) broadcastLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *dvRun) fail(err error) {
	d.mu.Lock()
	if !d.done {
		d.done, d.err = true, err
		d.broadcastLocked()
	}
	d.mu.Unlock()
}

// close stops the sidecar and releases any lookup waiting for metadata.
func (d *dvRun) close() {
	if d == nil {
		return
	}
	d.closeOnce.Do(func() {
		d.stop.Store(true)
		if d.cancel != nil {
			d.cancel()
		}
		close(d.stopCh)
		// Closing the read end unblocks the stdout copy goroutine as well as
		// the reader, so a stopped sidecar's process can always be reaped even
		// when the writer is blocked on a full pipe.
		if d.pipeR != nil {
			_ = d.pipeR.Close()
		}
		if d.proc != nil {
			go d.proc.Stop()
		}
		d.mu.Lock()
		if !d.done {
			d.done = true
			if d.err == nil {
				d.err = errors.New("Dolby Vision metadata source stopped")
			}
			d.broadcastLocked()
		}
		d.mu.Unlock()
	})
}

// read parses the sidecar's fMP4 stream. moof+mdat pairs carry the copied
// source access units; their RPUs are converted with dovi_tool editor mode 2
// and indexed by the sidecar's presentation clock.
func (d *dvRun) read(pr io.Reader, tool string) {
	br := bufio.NewReaderSize(pr, 1<<20)
	var init dv81Init
	hasInit := false
	var moof []byte
	var moofHdr int
	for {
		header := make([]byte, 8)
		if _, err := io.ReadFull(br, header); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			d.fail(fmt.Errorf("read Dolby Vision metadata source: %w", err))
			return
		}
		size := uint64(binary.BigEndian.Uint32(header[:4]))
		typ := string(header[4:8])
		hdr := 8
		if size == 1 {
			ext := make([]byte, 8)
			if _, err := io.ReadFull(br, ext); err != nil {
				d.fail(fmt.Errorf("read Dolby Vision metadata source: %w", err))
				return
			}
			size = binary.BigEndian.Uint64(ext)
			header = append(header, ext...)
			hdr = 16
		}
		if typ == "mdat" {
			// Read the payload with the moof that precedes it, then convert.
			payload, err := readDVBoxPayload(br, size, hdr, maxDVSegment)
			if err != nil {
				d.fail(fmt.Errorf("read Dolby Vision metadata mdat: %w", err))
				return
			}
			if moof == nil {
				continue
			}
			mdatFull := append(append([]byte(nil), header...), payload...)
			data := append(append([]byte(nil), moof...), mdatFull...)
			if !hasInit {
				d.fail(errors.New("Dolby Vision metadata source has no initialization segment"))
				return
			}
			moofBox := mp4Box{typ: "moof", start: 0, end: len(moof), hdr: moofHdr}
			mdatBox := mp4Box{typ: "mdat", start: len(moof), end: len(data), hdr: hdr}
			// Collect each AU's RPU with that AU's presentation time. The
			// sidecar fragments are in decode order and dovi_tool editor
			// preserves file order, so the output units pair back by index;
			// sorting by presentation time then gives the PTS-indexed table.
			var pts []int64
			var payloads [][]byte
			var collectErr error
			f, count, err := parseDVFragment(data, moofBox, mdatBox, init, nil, false, func(sample *dvSample, rpu []byte) error {
				if rpu == nil {
					collectErr = errors.New("Dolby Vision source sample has no RPU")
					return collectErr
				}
				pts = append(pts, sample.pts)
				payloads = append(payloads, append([]byte(nil), rpu...))
				return nil
			})
			_ = f
			moof = nil
			if err != nil {
				d.fail(fmt.Errorf("parse Dolby Vision metadata fragment: %w", err))
				return
			}
			if collectErr != nil {
				d.fail(fmt.Errorf("parse Dolby Vision metadata fragment: %w", collectErr))
				return
			}
			if count == 0 {
				continue
			}
			if len(payloads) != count {
				d.fail(errors.New("Dolby Vision metadata sample count mismatch"))
				return
			}
			var input bytes.Buffer
			for _, p := range payloads {
				input.Write(rpuStart)
				input.Write(p)
			}
			outW, outH, scaleX, scaleY := d.outputScale()
			converted, err := convertRPUsScaled(d.context(), d.s.m.runner, tool, d.r.spec.Dir, input.Bytes(), count, outW, outH, scaleX, scaleY)
			if err != nil {
				d.fail(err)
				return
			}
			entries := make([]dvRPUEntry, count)
			for i := range converted {
				entries[i] = dvRPUEntry{pts: pts[i], nal: converted[i]}
			}
			d.store(entries)
			if !d.waitLead() {
				return
			}
			continue
		}
		payload, err := readDVBoxPayload(br, size, hdr, maxDVControlBytes)
		if err != nil {
			d.fail(fmt.Errorf("read Dolby Vision metadata box %s: %w", typ, err))
			return
		}
		switch typ {
		case "moof":
			moof = append(append([]byte(nil), header...), payload...)
			moofHdr = hdr
		case "moov":
			full := append(append([]byte(nil), header...), payload...)
			cfg, err := dvInitFromInit(full)
			if err != nil {
				d.fail(fmt.Errorf("Dolby Vision metadata source init: %w", err))
				return
			}
			init, hasInit = cfg, true
		case "ftyp", "styp", "free", "skip", "sidx", "mfra", "mfro":
			// No sample data.
		default:
			// Unknown top-level metadata can be ignored; fragments are what
			// carry the RPUs.
		}
	}
	if d.stop.Load() {
		d.mu.Lock()
		if !d.done {
			d.done = true
			d.broadcastLocked()
		}
		d.mu.Unlock()
		return
	}
	d.mu.Lock()
	d.done = true
	var exitErr error
	if d.proc != nil {
		if err := d.proc.Err(); err != nil {
			exitErr = fmt.Errorf("Dolby Vision metadata source exited: %w (%s)", err, d.stderr.String())
		}
	}
	if d.err == nil {
		d.err = exitErr
	}
	d.broadcastLocked()
	d.mu.Unlock()
}

func readDVBoxPayload(br io.Reader, size uint64, hdr, limit int) ([]byte, error) {
	if size == 0 {
		data, err := io.ReadAll(io.LimitReader(br, int64(limit)+1))
		if err != nil {
			return nil, err
		}
		if len(data) > limit {
			return nil, errors.New("Dolby Vision metadata box is too large")
		}
		return data, nil
	}
	if size < uint64(hdr) {
		return nil, errors.New("invalid Dolby Vision metadata box size")
	}
	n := size - uint64(hdr)
	if n > uint64(limit) {
		return nil, errors.New("Dolby Vision metadata box is too large")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (d *dvRun) context() context.Context {
	if d.ctx != nil {
		return d.ctx
	}
	return context.Background()
}

func (d *dvRun) outputScale() (outW, outH int, scaleX, scaleY float64) {
	v := d.s.info.Video()
	if v == nil || v.Width <= 0 || v.Height <= 0 {
		return 0, 0, 1, 1
	}
	w, h := DecisionOutputSize(v, d.r.spec.Decision)
	if w <= 0 || h <= 0 {
		return 0, 0, 1, 1
	}
	return w, h, float64(w) / float64(v.Width), float64(h) / float64(v.Height)
}

func (d *dvRun) store(entries []dvRPUEntry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].pts < entries[j].pts })
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.rpus) == 0 || entries[0].pts >= d.rpus[len(d.rpus)-1].pts {
		d.rpus = append(d.rpus, entries...)
	} else {
		merged := make([]dvRPUEntry, 0, len(d.rpus)+len(entries))
		i, j := 0, 0
		for i < len(d.rpus) && j < len(entries) {
			if d.rpus[i].pts <= entries[j].pts {
				merged = append(merged, d.rpus[i])
				i++
			} else {
				merged = append(merged, entries[j])
				j++
			}
		}
		merged = append(merged, d.rpus[i:]...)
		merged = append(merged, entries[j:]...)
		d.rpus = merged
	}
	if n := len(d.rpus); n > 0 {
		d.lastPTS = d.rpus[n-1].pts
	}
	if !d.hasPTS {
		d.startPTS, d.hasPTS = entries[0].pts, true
		if d.consumed < d.startPTS {
			d.consumed = d.startPTS
		}
	}
	d.broadcastLocked()
}

// waitLead throttles the sidecar to a bounded lead over the consumed output
// clock. It reports false when stopped.
func (d *dvRun) waitLead() bool {
	for {
		d.mu.Lock()
		if d.stop.Load() {
			d.mu.Unlock()
			return false
		}
		if d.done || d.lastPTS-d.consumed <= int64(dvSidecarLead) {
			d.mu.Unlock()
			return true
		}
		ch := d.changed
		d.mu.Unlock()
		select {
		case <-ch:
		case <-d.stopCh:
			return false
		}
	}
}

// lookup returns the converted RPU for one encoded sample's presentation
// time, waiting until the sidecar has reached it.
func (d *dvRun) lookup(sample *dvSample) ([]byte, error) {
	for {
		d.mu.Lock()
		if d.err != nil {
			err := d.err
			d.mu.Unlock()
			return nil, err
		}
		if d.done || d.lastPTS >= sample.pts {
			nal, err := d.findLocked(sample.pts)
			if err == nil && sample.pts > d.consumed {
				d.consumed = sample.pts
				d.broadcastLocked()
			}
			d.mu.Unlock()
			return nal, err
		}
		ch := d.changed
		d.mu.Unlock()
		select {
		case <-ch:
		case <-d.stopCh:
			return nil, errors.New("Dolby Vision metadata source stopped")
		}
	}
}

func (d *dvRun) findLocked(pts int64) ([]byte, error) {
	if len(d.rpus) == 0 {
		return nil, fmt.Errorf("no Dolby Vision metadata for presentation time %s", time.Duration(pts))
	}
	i := sort.Search(len(d.rpus), func(i int) bool { return d.rpus[i].pts >= pts })
	best := -1
	var bestDiff int64
	for _, k := range []int{i - 1, i} {
		if k < 0 || k >= len(d.rpus) {
			continue
		}
		diff := d.rpus[k].pts - pts
		if diff < 0 {
			diff = -diff
		}
		if best < 0 || diff < bestDiff {
			best, bestDiff = k, diff
		}
	}
	if best < 0 || bestDiff > int64(dvPTSMatchWindow) {
		// The encoder's frame timing can differ from the source's sample PTS:
		// FFmpeg fills variable-frame-rate gaps by duplicating frames and can
		// extend past the source's last RPU (for example trailing frames beyond
		// an MP4 edit-list duration). Those frames have no exact RPU; accept the
		// nearest one when it lies within the surrounding source frame interval
		// (the gap that the encoder filled), not an arbitrary distance away.
		var gap int64
		switch {
		case i == 0 && len(d.rpus) > 1:
			gap = d.rpus[1].pts - d.rpus[0].pts
		case i >= len(d.rpus) && len(d.rpus) > 1:
			gap = d.rpus[len(d.rpus)-1].pts - d.rpus[len(d.rpus)-2].pts
		case i > 0 && i < len(d.rpus):
			gap = d.rpus[i].pts - d.rpus[i-1].pts
		}
		if best < 0 || bestDiff > gap+int64(dvPTSMatchWindow) {
			return nil, fmt.Errorf("no Dolby Vision metadata near presentation time %s (nearest %s away)", time.Duration(pts), time.Duration(bestDiff))
		}
	}
	return d.rpus[best].nal, nil
}

// dvSidecarArgs builds the video-copy fMP4 command reading the same input and
// seek as the encoder. It only supports the plain VOD fMP4 HLS/DASH run shape
// the encoder conversion uses; other shapes keep the HDR10 base layer.
func dvSidecarArgs(s runSpec) ([]string, error) {
	d := s.Decision
	v := s.Info.Video()
	switch {
	case !d.ConvertDolbyVision || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap:
		return nil, errors.New("not an encoded Dolby Vision conversion")
	case v == nil || d.Container != ContainerFMP4:
		return nil, errors.New("encoded Dolby Vision conversion needs an HEVC fMP4 output")
	case s.LiveInput || s.LoopInput || s.ArchiveInput || s.MeasuredArchive || s.RTXTimeline || s.HealTimestamps:
		return nil, errors.New("encoded Dolby Vision conversion needs a plain seekable VOD run")
	case s.RampClock:
		return nil, errors.New("encoded Dolby Vision conversion does not support fast-start ramp clocks")
	case s.Protocol != "" && s.Protocol != core.ProtocolHLS && s.Protocol != core.ProtocolDASH:
		return nil, errors.New("encoded Dolby Vision conversion needs HLS or DASH output")
	case s.Target != nil || s.PictureCrop != nil:
		return nil, errors.New("encoded Dolby Vision conversion does not support a cropped output contract")
	case s.Info.Container == "mpegts" || s.Info.Container == "mpeg":
		return nil, errors.New("encoded Dolby Vision conversion does not support an MPEG-TS source")
	case s.Start > 0 && (len(inputTimestampArgs(s)) == 0 || !s.titleClock()):
		return nil, errors.New("encoded Dolby Vision conversion needs the source title clock")
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-nostats", "-y"}
	args = append(args, inputSafetyArgs(s.Input, false)...)
	args = append(args, httpInputArgs(s.Input, true)...)
	args = appendInputHeaders(args, s.commandHeaders())
	if s.BigProbe {
		args = append(args, "-probesize", "50000000", "-analyzeduration", "10000000")
	} else {
		args = append(args, "-probesize", "5000000", "-analyzeduration", "2000000")
	}
	args = append(args, inputTimestampArgs(s)...)
	if s.Start > 0 {
		args = append(args, "-ss", secs(s.Start))
	}
	args = append(args, "-i", s.Input,
		"-map", inputStream(s, v), "-an", "-sn", "-dn",
		// The sidecar's own init is never delivered: use the hev1 sample entry
		// so FFmpeg writes the full hvcC when the source is MP4/HEV1 (with
		// hvc1 the muxer leaves an empty hvcC for in-band parameter sets).
		"-c:v", "copy", "-tag:v", "hev1", "-avoid_negative_ts", "disabled", "-use_editlist", "0",
		// Group by time instead of keyframes: with edit lists disabled,
		// frag_keyframe writes one sample per fragment on streams whose first
		// packets have a negative DTS. Two-second fragments keep the dovi_tool
		// batch count tied to duration, not frame count.
		"-movflags", "+empty_moov+default_base_moof+frag_discont+skip_sidx", "-frag_duration", "2000000",
		"-f", "mp4", "pipe:1")
	return args, nil
}

// dvActive reports whether this run must convert encoded Dolby Vision 8.1.
func dvActive(d core.Decision) bool {
	return d.ConvertDolbyVision && !d.VideoCopy
}

// dvStopContext returns a context that is canceled when the session's encoder
// is stopped (close or seek/restart), so metadata waits and dovi_tool runs do
// not outlive the run.
func (s *Session) dvStopContext() (context.Context, context.CancelFunc) {
	var stop <-chan struct{}
	if s.encoder != nil {
		stop = s.encoder.cancel
	}
	return stopContext(stop)
}

// startDVRunLocked starts the metadata sidecar for an encoded conversion run.
// The caller holds s.mu.
func (s *Session) startDVRunLocked(r *run) {
	if !dvActive(r.spec.Decision) || r.dv != nil {
		return
	}
	tool := s.hardware().doviTool
	if tool == "" {
		r.dv = &dvRun{stopCh: make(chan struct{}), changed: make(chan struct{}), done: true, err: errors.New("dovi_tool is unavailable")}
		return
	}
	args, err := dvSidecarArgs(r.spec)
	if err != nil {
		r.dv = &dvRun{stopCh: make(chan struct{}), changed: make(chan struct{}), done: true, err: err}
		return
	}
	r.dv = newDVRun(s, r, args, tool, s.hardware().ffmpeg)
	if err := r.dv.errOrNil(); err != nil {
		s.log.Warn("Dolby Vision metadata source did not start", "run", r.seq, "err", err)
	}
}

func (d *dvRun) errOrNil() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// dvRunStop stops a run's sidecar. It is safe on nil and repeated calls.
func (r *run) dvRunStop() {
	if r != nil && r.dv != nil {
		r.dv.close()
	}
}

// convertDVEncodedSegment injects converted profile 8.1 RPUs into an encoded
// HEVC fMP4 HLS segment before it is published.
func (s *Session) convertDVEncodedSegment(r *run, path string, ctx context.Context) error {
	if !dvActive(r.spec.Decision) {
		return nil
	}
	if r.dv == nil {
		return errors.New("Dolby Vision metadata source is not running")
	}
	if err := r.dv.errOrNil(); err != nil {
		return err
	}
	// Patch the run's init first so the emitted fMP4 declares DV8.1 even when
	// the first segment has no publication work (audio-only lead-in). The
	// helper also re-patches an init rewritten by a chunked re-initialization.
	cfg, err := s.ensureDV81Init(r)
	if err != nil {
		return fmt.Errorf("prepare Dolby Vision output init: %w", err)
	}
	seg, err := parseDVSegment(path)
	if err != nil {
		return err
	}
	data, boxes := seg.data, seg.boxes
	var output bytes.Buffer
	// Preserve a leading styp exactly once; every rewritten fragment follows.
	wroteStyp := false
	count := 0
	for i := 0; i < len(boxes); i++ {
		switch boxes[i].typ {
		case "styp", "sidx", "free", "skip":
			if boxes[i].typ == "styp" && !wroteStyp {
				output.Write(data[boxes[i].start:boxes[i].end])
				wroteStyp = true
			}
		case "moof":
			if i+1 == len(boxes) || boxes[i+1].typ != "mdat" {
				return errDVLayout
			}
			seenPTS := make(map[int64]struct{}, 64)
			f, n, err := parseDVFragment(data, boxes[i], boxes[i+1], cfg, nil, false, func(sample *dvSample, _ []byte) error {
				if _, dup := seenPTS[sample.pts]; dup {
					return fmt.Errorf("duplicate encoded presentation time %s: cannot attach one RPU per picture", time.Duration(sample.pts))
				}
				seenPTS[sample.pts] = struct{}{}
				nal, err := r.dv.lookup(sample)
				if err != nil {
					return err
				}
				return appendDVUnit(sample, nal)
			})
			if err != nil {
				return err
			}
			if err := rewriteDVFragment(&output, data, f, cfg.nalLength, nil); err != nil {
				return err
			}
			count += n
			i++
		default:
			return fmt.Errorf("%w: %s", errDVLayout, boxes[i].typ)
		}
	}
	if count == 0 {
		return nil
	}
	if err := replaceDVFile(path, func(w io.Writer) error {
		_, err := w.Write(output.Bytes())
		return err
	}); err != nil {
		return err
	}
	return nil
}

// convertRPUsScaled converts raw source RPUs to profile 8.1. When the output
// is scaled, the L5 active-area offsets are scaled with the picture so a
// 1080p encode of a 4K letterboxed frame is not inset for 4K pixels.
func convertRPUsScaled(ctx context.Context, runner Runner, tool, dir string, input []byte, count, outW, outH int, scaleX, scaleY float64) ([][]byte, error) {
	if (scaleX == 1 && scaleY == 1) || outW == 0 || outH == 0 {
		return convertRPUs(ctx, runner, tool, dir, input, count)
	}
	work, err := os.MkdirTemp(dir, ".rpu-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	in, out := filepath.Join(work, "input.bin"), filepath.Join(work, "output.bin")
	mode, l5 := filepath.Join(work, "mode.json"), filepath.Join(work, "level5.json")
	if err := os.WriteFile(in, input, 0600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	stderr := &tailWriter{}
	if err := runner.Run(ctx, Command{Path: tool, Args: []string{"export", "-i", in, "-d", "level5=" + l5}, Stderr: stderr}); err != nil {
		return nil, fmt.Errorf("export Dolby Vision active area: %w (%s)", err, stderr.String())
	}
	raw, err := os.ReadFile(l5)
	if err != nil {
		return nil, err
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse Dolby Vision active area: %w", err)
	}
	cfg["mode"] = 2
	if aa, ok := cfg["active_area"].(map[string]any); ok {
		// Export writes crop=true unconditionally; an existing preset describes
		// letterbox bars and must be scaled, not cropped away.
		aa["crop"] = false
		if presets, ok := aa["presets"].([]any); ok {
			for _, p := range presets {
				preset, ok := p.(map[string]any)
				if !ok {
					continue
				}
				for _, k := range []string{"top", "bottom"} {
					preset[k] = int(math.Round(numberValue(preset[k]) * scaleY))
				}
				for _, k := range []string{"left", "right"} {
					preset[k] = int(math.Round(numberValue(preset[k]) * scaleX))
				}
			}
		}
	}
	edited, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(mode, edited, 0600); err != nil {
		return nil, err
	}
	if err := runner.Run(ctx, Command{Path: tool, Args: []string{"editor", "-i", in, "-j", mode, "-o", out}, Stderr: stderr}); err != nil {
		return nil, fmt.Errorf("convert Dolby Vision metadata: %w (%s)", err, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, rpuStart) {
		return nil, errors.New("invalid Dolby Vision metadata output")
	}
	units := bytes.Split(data[len(rpuStart):], rpuStart)
	if len(units) != count {
		return nil, fmt.Errorf("Dolby Vision converter returned %d of %d metadata units", len(units), count)
	}
	for i, unit := range units {
		if len(unit) < 3 || unit[0] != 0x19 {
			return nil, errors.New("Dolby Vision converter returned an invalid RPU")
		}
		units[i] = append([]byte{0x7c, 0x01}, unit...)
	}
	return units, nil
}

func numberValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}
