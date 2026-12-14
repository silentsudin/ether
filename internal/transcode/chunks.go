package transcode

import (
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/container/ebml"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Chunked HLS runs.
//
// A session whose plan was built from the source's keyframe index
// (Timeline.Keyframed) cannot let ffmpeg's segmenters choose the cuts:
// they cut at the first keyframe at or after start+k*segment_length, with
// k counting the cuts made, and a restart (seek, failover, rung switch)
// resets k. With 2.5s keyframes and 4s segments that makes 5,5,2.5,...
// segments where the plan lists 5,5,5,...; with 10s keyframes it makes
// fewer segments than the playlist advertises and the tail 404s. A copy
// restart also begins at the keyframe before its seek point.
//
// Such runs instead cut at every keyframe into a chunk directory, and the
// session assigns each chunk to the plan segment its first timestamp falls
// in (the slotter shared with DASH), concatenates the chunks of a segment
// and drops the keyframe interval a remux restart reads before its seek
// point. Encoded runs force their keyframes at the plan's boundaries.
//
// Unindexed Matroska copies publish measured cuts (mkv_measured.go).
// Other copies without a keyframe index are chunked onto their nominal plan: every segment starts on a keyframe, so it decodes on its
// own after a seek; a segment inside a GOP longer than a segment repeats
// that GOP (an empty fragment for HLS fMP4).

// chunkCutFor is the chunked muxer segment length for a session segment
// length: a fraction of a segment, at most half a second.
func chunkCutFor(segDur time.Duration) time.Duration {
	c := segDur / 8
	if c > 500*time.Millisecond {
		c = 500 * time.Millisecond
	}
	if c < 40*time.Millisecond {
		c = 40 * time.Millisecond
	}
	return c
}

// maxForcedKeySegments bounds the boundaries one chunked encode forces
// keyframes at (one command line argument); the run chains a new one
// there.
const maxForcedKeySegments = 400

// tsMuxDelay is what ffmpeg's MPEG-TS muxer adds to every timestamp
// (2 x the default 0.7s -muxdelay) unless mpegts_copyts is set.
const tsMuxDelay = 1400 * time.Millisecond

// maxChunkParseRetries bounds consecutive live polls that fail to parse the
// same listed chunk before failing the run so normal retry/failover runs.
// The run also gets maxChunkParseRetries-1 regular poll intervals from the
// first error (600 ms at the default 150 ms; see retryParseErr), so polling
// faster does not shorten the window.
const maxChunkParseRetries = 5

// maxReinitChunks bounds consecutive fMP4 re-init chunks (moov without moof)
// skipped without seeing a media fragment.
const maxReinitChunks = 32

// chunkRun is one chunked run's bookkeeping, owned by its watch goroutine.
type chunkRun struct {
	dir                 string // ffmpeg writes chunks here
	container           string
	initPath            string        // fMP4: the run's init segment
	startAt             time.Duration // media start of the run's first segment
	next                int           // playlist entries consumed
	sl                  *slotter
	fmp4Tracks          []trackInit // fMP4 tracks from initPath, once read
	fmp4Read            bool
	vTrack              uint32 // fMP4 video track and timescale, once read
	vScale              uint32
	vShift              int64 // fMP4 video edit list shift (trackInit.EditShift)
	vBad                bool  // fMP4 video edit list unreadable
	audioOnlyChunk      bool  // the current fragment has no samples for the video track
	requireVideoSamples bool
	mkvVideo            uint64 // Matroska video TrackNumber and NAL length size, once read
	mkvNALLen           int
	mkvRead             bool
	// The published Matroska segment a player continuing into the run
	// holds (heldSeg), once read: its last video frame and the stream it
	// came from (mkvSource).
	heldRead, heldOK bool
	heldSeg          int
	heldEnd          time.Duration
	heldSource       string
	// The published segment whose media the run's preroll repeated.
	prerollOK    bool
	prerollSeg   int
	reinitDone   bool // fMP4: took init from the first complete in-band moov
	needReinit   bool // fMP4: saw an incomplete in-band moov and still need a complete one
	needChunkEnd bool // fMP4: skipped a moov-only chunk whose buffered samples spill into the next chunk
	reinitSkips  int  // consecutive moov-only chunks skipped
	parseErrAt   int  // playlist index of consecutive live parse errors
	parseErrs    int  // consecutive live parse errors at parseErrAt
	failed       bool // output that cannot be published: see failChunkRun
	// parseErrFrom is when the first of parseErrs happened.
	parseErrFrom time.Time
	tsBoundary   *tsDiscontinuity
}

// chunkStart is the media time a chunk starts at (its first video
// timestamp), in the run's -ss clock.
var (
	errNegativeFMP4DecodeTime = errors.New("fmp4: negative decode time")
	errNoFMP4Track            = errors.New("fmp4: no track")
)

func (cr *chunkRun) chunkStart(path string) (time.Duration, error) {
	return cr.chunkStartWithEdits(path, nil)
}

func (cr *chunkRun) chunkStartWithEdits(path string, edits *runEdits) (time.Duration, error) {
	switch cr.container {
	case ContainerFMP4:
		if !cr.fmp4Read {
			b, err := os.ReadFile(cr.initPath)
			if err != nil {
				return 0, err
			}
			tracks, err := parseInitTracks(b)
			if err != nil {
				return 0, err
			}
			if edits != nil && len(edits.unpatchedShift) > 0 {
				for i := range tracks {
					if shift, ok := edits.unpatchedShift[tracks[i].TrackID]; ok {
						tracks[i].EditShift = shift
					}
				}
			}
			cr.fmp4Tracks = tracks
			cr.fmp4Read = true
			v := tracks[0]
			for _, t := range tracks {
				if t.Handler == "vide" {
					v = t
					break
				}
			}
			cr.vTrack, cr.vScale, cr.vShift, cr.vBad = v.TrackID, v.Timescale, v.EditShift, v.EditBad
		}
		if cr.vBad {
			return 0, errors.New("fmp4: unreadable video edit list")
		}
		// The edit list is the run's own: a restart starting on an
		// open-GOP keyframe has a larger first composition offset.
		ct, err := fmp4TrackStart(path, cr.vTrack, cr.vScale, cr.requireVideoSamples)
		cr.audioOnlyChunk = errors.Is(err, errNoFMP4Track)
		if err == nil {
			return ct - ticksToDuration(cr.vShift, cr.vScale), nil
		}
		if errors.Is(err, errNoFMP4Track) {
			// An audio-only opening or credits-tail chunk has no video traf
			// in moof; place it by the earliest present track, matching
			// tsChunkStart and mkvChunkStart.
			var best time.Duration
			have := false
			for _, t := range cr.fmp4Tracks {
				if t.TrackID == cr.vTrack || t.Timescale == 0 {
					continue
				}
				if t.EditBad {
					return 0, fmt.Errorf("fmp4: unreadable edit list on track %d", t.TrackID)
				}
				at, terr := fmp4ChunkStart(path, t.TrackID, t.Timescale)
				if terr != nil {
					if errors.Is(terr, errNoFMP4Track) {
						continue
					}
					return 0, terr
				}
				at -= ticksToDuration(t.EditShift, t.Timescale)
				if !have || at < best {
					best, have = at, true
				}
			}
			if have {
				return best, nil
			}
		}
		return 0, err
	case ContainerMatroska:
		if !cr.mkvRead {
			// Unreadable: Cluster Timestamps, as without a video track.
			cr.mkvVideo, cr.mkvNALLen, _ = mkvVideoTrack(cr.initPath)
			cr.mkvRead = true
		}
		return mkvChunkStart(path, cr.mkvVideo)
	default:
		return tsChunkStart(path)
	}
}

// tsChunkStart reads the first video PES timestamp of an MPEG-TS chunk
// (the first PES of any stream when there is no video PES).
func tsChunkStart(path string) (time.Duration, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	const pkt = 188
	buf := make([]byte, 512*pkt)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0, err
	}
	buf = buf[:n]
	first := int64(-1)
	for off := 0; off+pkt <= len(buf); {
		p := buf[off : off+pkt]
		if p[0] != 0x47 {
			off++ // resync
			continue
		}
		off += pkt
		if p[1]&0x40 == 0 { // not a payload unit start
			continue
		}
		afc := (p[3] >> 4) & 3
		o := 4
		if afc&2 != 0 {
			o += 1 + int(p[4])
		}
		if afc&1 == 0 || o+14 > pkt {
			continue
		}
		pes := p[o:]
		if pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || pes[7]&0x80 == 0 {
			continue
		}
		t := pes[9:14]
		pts := int64(t[0]>>1&7)<<30 | int64(t[1])<<22 | int64(t[2]>>1)<<15 | int64(t[3])<<7 | int64(t[4]>>1)
		if id := pes[3]; id >= 0xE0 && id <= 0xEF {
			return ptsToMedia(pts), nil
		}
		if first < 0 {
			first = pts
		}
	}
	if first >= 0 {
		return ptsToMedia(first), nil
	}
	return 0, fmt.Errorf("mpegts: no timestamp in %s", filepath.Base(path))
}

func ptsToMedia(pts int64) time.Duration {
	return time.Duration(pts)*time.Second/90000 - tsMuxDelay
}

// fmp4ChunkStart reads the composition time of track's first sample (the
// earliest over all tracks when track is 0) in a fragmented MP4 chunk: its
// decode time plus its composition offset. A chunk starts on a keyframe,
// and an open-GOP keyframe (HEVC CRA) decodes before the leading pictures
// it presents after, so its decode time is early by more than the
// stream's reorder delay.
func fmp4ChunkStart(path string, track, timescale uint32) (time.Duration, error) {
	return fmp4TrackStart(path, track, timescale, false)
}

func fmp4TrackStart(path string, track, timescale uint32, requireSamples bool) (time.Duration, error) {
	if timescale == 0 {
		return 0, errors.New("fmp4: no timescale")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := st.Size()
	var hdr [16]byte
	for off := int64(0); off+8 <= size; {
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return 0, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:]))
		typ := string(hdr[4:8])
		switch boxSize {
		case 1:
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				return 0, err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:]))
		case 0:
			boxSize = size - off
		}
		if boxSize < 8 || boxSize > size-off {
			return 0, fmt.Errorf("fmp4: bad %q box in %s", typ, filepath.Base(path))
		}
		if typ != "moof" {
			off += boxSize
			continue
		}
		if boxSize > maxMoofSize {
			return 0, fmt.Errorf("fmp4: moof of %d bytes", boxSize)
		}
		b := make([]byte, boxSize)
		if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		var best int64
		found := false
		matchedTrack := false
		top, _ := readBoxes(b, 0, len(b))
		if len(top) == 0 {
			return 0, errShortBox
		}
		trafs, _ := readBoxes(b, top[0].start+top[0].hdr, top[0].end)
		for _, traf := range trafs {
			if traf.typ != "traf" {
				continue
			}
			var id uint32
			base := int64(-1)
			haveBase := false
			var cto int64
			haveRun, badRun := false, false
			kids, _ := readBoxes(b, traf.start+traf.hdr, traf.end)
			for _, k := range kids {
				p := k.payload(b)
				switch {
				case k.typ == "tfhd" && len(p) >= 8:
					id = binary.BigEndian.Uint32(p[4:])
				case k.typ == "tfdt" && len(p) >= 8:
					haveBase = true
					if p[0] == 1 && len(p) >= 12 {
						base = int64(binary.BigEndian.Uint64(p[4:]))
					} else {
						base = int64(binary.BigEndian.Uint32(p[4:]))
					}
				case k.typ == "trun" && !haveRun:
					var n uint32
					var ok bool
					cto, n, ok = trunFirstOffset(p)
					haveRun, badRun = n > 0, badRun || !ok
				}
			}
			// Players parse decode times for every track, even when only
			// the video track is used to place this chunk on the timeline.
			if haveBase && base < 0 {
				return 0, fmt.Errorf("%w on track %d in %s", errNegativeFMP4DecodeTime, id, filepath.Base(path))
			}
			if track != 0 && id != track {
				continue
			}
			matchedTrack = true
			if badRun {
				return 0, fmt.Errorf("fmp4: bad trun for track %d in %s", id, filepath.Base(path))
			}
			if base >= 0 && (!requireSamples || haveRun) && (!found || base+cto < best) {
				best, found = base+cto, true
			}
		}
		if !found {
			if requireSamples {
				off += boxSize
				continue
			}
			if track != 0 && !matchedTrack {
				return 0, fmt.Errorf("%w %d in %s", errNoFMP4Track, track, filepath.Base(path))
			}
			return 0, fmt.Errorf("fmp4: no decode time for track %d in %s", track, filepath.Base(path))
		}
		return ticksToDuration(best, timescale), nil
	}
	if requireSamples {
		return 0, fmt.Errorf("%w %d with samples in %s", errNoFMP4Track, track, filepath.Base(path))
	}
	return 0, fmt.Errorf("fmp4: no fragment in %s", filepath.Base(path))
}

// fmp4ChunkEnd reads the latest sample end time across all tracks in path.
// Like ssegment for Matroska, hlsenc cuts only on video keyframes and derives
// EXTINF from the video reference stream, so trailing audio at EOF can run
// past EXTINF in the final chunk.
func fmp4ChunkEnd(path string, tracks []trackInit) (time.Duration, bool, error) {
	if len(tracks) == 0 {
		return 0, false, nil
	}
	byID := make(map[uint32]trackInit, len(tracks))
	for _, t := range tracks {
		byID[t.TrackID] = t
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, false, err
	}
	size := st.Size()
	var hdr [16]byte
	var maxEnd time.Duration
	found := false
	for off := int64(0); off+8 <= size; {
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return 0, false, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:]))
		typ := string(hdr[4:8])
		switch boxSize {
		case 1:
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				return 0, false, err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:]))
		case 0:
			boxSize = size - off
		}
		if boxSize < 8 || boxSize > size-off {
			return 0, false, fmt.Errorf("fmp4: bad %q box in %s", typ, filepath.Base(path))
		}
		if typ == "moof" {
			if boxSize > maxMoofSize {
				return 0, false, fmt.Errorf("fmp4: moof of %d bytes", boxSize)
			}
			b := make([]byte, boxSize)
			if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
				return 0, false, err
			}
			top, _ := readBoxes(b, 0, len(b))
			if len(top) == 0 {
				return 0, false, errShortBox
			}
			trafs, _ := readBoxes(b, top[0].start+top[0].hdr, top[0].end)
			for _, traf := range trafs {
				if traf.typ != "traf" {
					continue
				}
				var id, defDur, samples uint32
				base := int64(-1)
				haveBase := false
				var dur int64
				kids, _ := readBoxes(b, traf.start+traf.hdr, traf.end)
				for _, k := range kids {
					p := k.payload(b)
					switch {
					case k.typ == "tfhd" && len(p) >= 8:
						flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
						id = binary.BigEndian.Uint32(p[4:8])
						pos := 8
						if flags&0x000001 != 0 {
							pos += 8
						}
						if flags&0x000002 != 0 {
							pos += 4
						}
						if flags&0x000008 != 0 && pos+4 <= len(p) {
							defDur = binary.BigEndian.Uint32(p[pos : pos+4])
						}
					case k.typ == "tfdt" && len(p) >= 8:
						haveBase = true
						if p[0] == 1 && len(p) >= 12 {
							base = int64(binary.BigEndian.Uint64(p[4:]))
						} else {
							base = int64(binary.BigEndian.Uint32(p[4:]))
						}
					case k.typ == "trun":
						d, n, ok := trunTotalDuration(p, defDur)
						if !ok {
							return 0, false, fmt.Errorf("fmp4: bad trun in %s", filepath.Base(path))
						}
						dur += d
						samples += n
					}
				}
				tr, ok := byID[id]
				if !ok || tr.Timescale == 0 || tr.EditBad || !haveBase || base < 0 || samples == 0 {
					continue
				}
				if dur == 0 && defDur == 0 && tr.DefaultDuration > 0 {
					dur = int64(samples) * int64(tr.DefaultDuration)
				}
				end := ticksToDuration(base+dur-tr.EditShift, tr.Timescale)
				if !found || end > maxEnd {
					maxEnd, found = end, true
				}
			}
		}
		off += boxSize
	}
	return maxEnd, found, nil
}

func trunTotalDuration(p []byte, defDur uint32) (int64, uint32, bool) {
	if len(p) < 8 {
		return 0, 0, false
	}
	flags := uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
	count := binary.BigEndian.Uint32(p[4:8])
	pos := 8
	if flags&0x000001 != 0 {
		pos += 4
	}
	if flags&0x000004 != 0 {
		pos += 4
	}
	stride := 0
	durOff := -1
	if flags&0x000100 != 0 {
		durOff = stride
		stride += 4
	}
	if flags&0x000200 != 0 {
		stride += 4
	}
	if flags&0x000400 != 0 {
		stride += 4
	}
	if flags&0x000800 != 0 {
		stride += 4
	}
	if pos > len(p) || int64(count)*int64(stride) > int64(len(p)-pos) {
		return 0, 0, false
	}
	if durOff < 0 {
		return int64(count) * int64(defDur), count, true
	}
	var sum int64
	for i := uint32(0); i < count; i++ {
		at := pos + int(i)*stride + durOff
		sum += int64(binary.BigEndian.Uint32(p[at : at+4]))
	}
	return sum, count, true
}

// emptyClusterSize is the size of emptyCluster's output.
const emptyClusterSize = 15

// emptyFMP4MaxSize bounds the size of an empty fMP4 placeholder; a larger
// segment holds samples and is not parsed to tell.
const emptyFMP4MaxSize = 4 << 10

// emptyCluster is a Matroska Cluster holding only its Timestamp (ms).
func emptyCluster(at time.Duration) []byte {
	ms := uint64(max(at, 0) / time.Millisecond)
	b := []byte{0x1F, 0x43, 0xB6, 0x75, 0x8A, 0xE7, 0x88}
	for i := 7; i >= 0; i-- {
		b = append(b, byte(ms>>(8*i)))
	}
	return b
}

// emptyFMP4Tracks is the video track an empty fragment is written for: the
// track id and media timescale from the session's init segment, needed so
// the fragment carries a well-formed track fragment.
type emptyFMP4Tracks struct {
	TrackID   uint32
	Timescale uint32
}

// emptyFMP4 is a fragmented MP4 segment holding no samples for one track.
// Sequential HLS fMP4 players that feed fragments into one continuous ISO
// BMFF stream (e.g. LG webOS GStreamer qtdemux) advance past it without
// seeing a backward tfdt jump inside a multi-segment GOP.
//
// ISO/IEC 14496-12 requires a moof to contain exactly one mfhd and one or
// more traf boxes; a moof with only mfhd is malformed and qtdemux (and
// other strict demuxers) reject it, looping to resync. This fragment is
// therefore styp + moof(mfhd + traf(tfhd + tfdt + empty trun)) + mdat, with
// the track's own id and a base media decode time placing it at segment n's
// start, so the timeline only ever moves forward.
func emptyFMP4(seq uint32, track emptyFMP4Tracks, baseDecodeTime uint64) []byte {
	trackID := track.TrackID
	if trackID == 0 {
		trackID = 1
	}
	var b []byte
	// styp: segment type, msdh/msix (a media segment).
	b = append(b,
		0, 0, 0, 24, 's', 't', 'y', 'p',
		'm', 's', 'd', 'h',
		0, 0, 0, 0,
		'm', 's', 'd', 'h', 'm', 's', 'i', 'x',
	)
	// traf: tfhd (16) + tfdt v1 (20) + trun v0 with 0 samples (16) = 52 + 8.
	trafSize := 8 + 16 + 20 + 16
	moofSize := 8 + 16 + trafSize // moof hdr + mfhd + traf
	b = append(b,
		byte(moofSize>>24), byte(moofSize>>16), byte(moofSize>>8), byte(moofSize),
		'm', 'o', 'o', 'f',
		// mfhd: version 0, flags 0, sequence number.
		0, 0, 0, 16, 'm', 'f', 'h', 'd',
		0, 0, 0, 0,
		byte(seq>>24), byte(seq>>16), byte(seq>>8), byte(seq),
		// traf.
		byte(trafSize>>24), byte(trafSize>>16), byte(trafSize>>8), byte(trafSize),
		't', 'r', 'a', 'f',
		// tfhd: version 0, flags default-base-is-moof (0x020000), track id.
		0, 0, 0, 16, 't', 'f', 'h', 'd',
		0x02, 0x00, 0x00, 0x00,
		byte(trackID>>24), byte(trackID>>16), byte(trackID>>8), byte(trackID),
		// tfdt: version 1, 64-bit base media decode time.
		0, 0, 0, 20, 't', 'f', 'd', 't',
		0x01, 0x00, 0x00, 0x00,
		byte(baseDecodeTime>>56), byte(baseDecodeTime>>48), byte(baseDecodeTime>>40), byte(baseDecodeTime>>32),
		byte(baseDecodeTime>>24), byte(baseDecodeTime>>16), byte(baseDecodeTime>>8), byte(baseDecodeTime),
		// trun: version 0, flags 0, sample count 0.
		0, 0, 0, 16, 't', 'r', 'u', 'n',
		0, 0, 0, 0,
		0, 0, 0, 0,
		// mdat: empty.
		0, 0, 0, 8, 'm', 'd', 'a', 't',
	)
	return b
}

// emptyFMP4DecodeTime converts a segment start to the video track's base
// media decode time in its media timescale, in integer math so the tick
// count is exact.
func emptyFMP4DecodeTime(start time.Duration, timescale uint32) uint64 {
	if timescale == 0 || start <= 0 {
		return 0
	}
	seconds, remainder := start/time.Second, start%time.Second
	return uint64(seconds)*uint64(timescale) + uint64(remainder)*uint64(timescale)/uint64(time.Second)
}

// chunkVint reads an EBML variable-length integer: an element ID (marker
// kept) or a size (marker stripped). It returns its length, 0 if invalid.
func chunkVint(b []byte, keepMarker bool) (uint64, int) {
	return ebml.Vint(b, keepMarker)
}

// assembleChunks makes dst one segment from consecutive chunk files: the
// first chunk renamed, the others appended (fMP4: without their own styp
// and sidx boxes, which describe a single chunk). The chunk files are
// consumed.
func assembleChunks(dst, container string, chunks []fmp4Chunk, remove func(string)) error {
	if len(chunks) == 0 {
		return errors.New("transcode: segment without chunks")
	}
	if len(chunks) == 1 {
		return os.Rename(chunks[0].path, dst)
	}
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	for i, c := range chunks {
		if container == ContainerFMP4 {
			err = copyMP4Boxes(out, c.path, i == 0)
		} else {
			err = appendFile(out, c.path)
		}
		if err != nil {
			return fail(err)
		}
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	for _, c := range chunks {
		remove(c.path)
	}
	return nil
}

func appendFile(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// copyMP4Boxes copies a media chunk's top-level boxes, skipping sidx, in-band
// ftyp/moov and (unless keepStyp) styp.
func copyMP4Boxes(w io.Writer, path string, keepStyp bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	var hdr [16]byte
	for off := int64(0); off < size; {
		if size-off < 8 {
			return errShortBox
		}
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:]))
		typ := string(hdr[4:8])
		switch boxSize {
		case 1:
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				return err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:]))
		case 0:
			boxSize = size - off
		}
		if boxSize < 8 || boxSize > size-off {
			return fmt.Errorf("fmp4: bad %q box in %s", typ, filepath.Base(path))
		}
		if typ != "sidx" && typ != "ftyp" && typ != "moov" && (typ != "styp" || keepStyp) {
			if _, err := io.Copy(w, io.NewSectionReader(f, off, boxSize)); err != nil {
				return err
			}
		}
		off += boxSize
	}
	return nil
}

// retryParseErr notes a live parse error of the listed chunk at cr.next and
// reports whether to poll it again. The run fails only after
// maxChunkParseRetries consecutive errors spanning at least window.
func (cr *chunkRun) retryParseErr(now time.Time, window time.Duration) bool {
	if cr.parseErrAt != cr.next || cr.parseErrs == 0 {
		cr.parseErrAt = cr.next
		cr.parseErrs = 0
		cr.parseErrFrom = now
	}
	cr.parseErrs++
	return cr.parseErrs < maxChunkParseRetries || now.Sub(cr.parseErrFrom) < window
}

// chunkParseRetryWindow is the time a listed chunk may keep failing to
// parse: maxChunkParseRetries polls at the regular interval, from the first
// error to the last.
func (s *Session) chunkParseRetryWindow() time.Duration {
	if s.m == nil {
		return 0
	}
	return time.Duration(maxChunkParseRetries-1) * s.m.opts.pollInterval
}

func (cr *chunkRun) fmp4InitPath(r *run) string {
	if cr.initPath != "" {
		return cr.initPath
	}
	if r != nil && r.spec.InitName != "" {
		return filepath.Join(r.spec.Dir, r.spec.InitName)
	}
	return ""
}

func (cr *chunkRun) resetFMP4Init(r *run) {
	cr.fmp4Tracks = nil
	cr.fmp4Read = false
	cr.vTrack = 0
	cr.vScale = 0
	cr.vShift = 0
	cr.vBad = false
	if r != nil && (r.edits == nil || !r.edits.published) {
		r.edits = nil
	}
}

// prepareFMP4Chunk handles in-band moov boxes written by ffmpeg's hls/mp4
// muxer when an initial cut could not finalize moov (for example before EAC3
// packets were parsed): a chunk holding moov without moof is treated as a
// re-init and skipped, the init is taken from the first complete moov, and
// any in-band ftyp/moov preceding a moof is stripped before retained-clock
// shifting or single-chunk segment rename.
func (cr *chunkRun) prepareFMP4Chunk(path string, r *run) (skip bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return false, err
	}
	size := st.Size()
	var (
		ftypBytes []byte
		moovBytes []byte
		hasMoov   bool
		hasMoof   bool
		hdr       [16]byte
	)
	for off := int64(0); off < size; {
		if size-off < 8 {
			f.Close()
			return false, errShortBox
		}
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			f.Close()
			return false, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		switch boxSize {
		case 1:
			if size-off < 16 {
				f.Close()
				return false, errShortBox
			}
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				f.Close()
				return false, err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
		case 0:
			boxSize = size - off
		}
		if boxSize < 8 || boxSize > size-off {
			f.Close()
			return false, fmt.Errorf("fmp4: bad %q box in %s", typ, filepath.Base(path))
		}
		switch typ {
		case "ftyp":
			if ftypBytes == nil && boxSize <= maxMoofSize {
				b := make([]byte, boxSize)
				if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
					f.Close()
					return false, err
				}
				ftypBytes = b
			}
		case "moov":
			if boxSize > maxMoofSize {
				f.Close()
				return false, fmt.Errorf("fmp4: moov of %d bytes", boxSize)
			}
			if !hasMoov {
				b := make([]byte, boxSize)
				if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
					f.Close()
					return false, err
				}
				moovBytes = b
				hasMoov = true
			}
		case "moof":
			hasMoof = true
		}
		off += boxSize
	}
	if err := f.Close(); err != nil {
		return false, err
	}

	initPath := cr.fmp4InitPath(r)
	if !hasMoov {
		if !hasMoof {
			return false, fmt.Errorf("fmp4: no fragment in %s", filepath.Base(path))
		}
		if cr.needReinit && !cr.reinitDone {
			if initPath != "" && fmp4InitFileComplete(initPath) {
				cr.resetFMP4Init(r)
				cr.reinitDone = true
				cr.needReinit = false
			} else {
				return false, errors.New("fmp4: incomplete init before media fragment")
			}
		}
		return false, nil
	}

	if !hasMoof {
		if !cr.reinitDone && !cr.fmp4Read {
			if isCompleteFMP4Moov(moovBytes) {
				if initPath == "" {
					return false, errors.New("fmp4: no init path for re-init chunk")
				}
				if err := writeReinitFile(initPath, ftypBytes, moovBytes); err != nil {
					return false, err
				}
				cr.initPath = initPath
				cr.resetFMP4Init(r)
				cr.reinitDone = true
				cr.needReinit = false
			} else {
				cr.needReinit = true
				cr.needChunkEnd = true
			}
		}
		return true, nil
	}

	if !cr.reinitDone && !cr.fmp4Read {
		if isCompleteFMP4Moov(moovBytes) {
			if cr.needReinit || initPath == "" || !fmp4InitFileComplete(initPath) {
				if initPath == "" {
					return false, errors.New("fmp4: no init path for re-init chunk")
				}
				if err := writeReinitFile(initPath, ftypBytes, moovBytes); err != nil {
					return false, err
				}
				cr.initPath = initPath
				cr.resetFMP4Init(r)
			}
			cr.reinitDone = true
			cr.needReinit = false
		} else if cr.needReinit || initPath == "" || !fmp4InitFileComplete(initPath) {
			return false, errors.New("fmp4: incomplete moov in chunk")
		}
	}
	if err := stripInBandInitBoxes(path); err != nil {
		return false, err
	}
	return false, nil
}

func fmp4InitFileComplete(initPath string) bool {
	b, err := os.ReadFile(initPath)
	if err != nil || hasUnclosedMP4Box(b, 0, len(b)) {
		return false
	}
	top, err := readBoxes(b, 0, len(b))
	if err != nil {
		return false
	}
	for _, x := range top {
		if x.typ == "moov" {
			return isCompleteFMP4Moov(b[x.start:x.end])
		}
	}
	return false
}

// isCompleteFMP4Moov reports whether moovBytes is a closed fragmented-MP4 moov
// with mvex/trex and complete track descriptions (including dec3/dac3 for
// E-AC-3/AC-3 tracks).
func isCompleteFMP4Moov(moovBytes []byte) bool {
	if len(moovBytes) < 8 || hasUnclosedMP4Box(moovBytes, 0, len(moovBytes)) {
		return false
	}
	top, err := readBoxes(moovBytes, 0, len(moovBytes))
	if err != nil || len(top) != 1 || top[0].typ != "moov" {
		return false
	}
	moov := top[0]
	mvex, ok := child(moovBytes, moov, "mvex")
	if !ok {
		return false
	}
	if _, ok := child(moovBytes, mvex, "trex"); !ok {
		return false
	}
	kids, err := readBoxes(moovBytes, moov.start+moov.hdr, moov.end)
	if err != nil {
		return false
	}
	traks := 0
	for _, k := range kids {
		if k.typ != "trak" {
			continue
		}
		ti, err := parseTrak(moovBytes, moov, k)
		if err != nil || ti.EditBad {
			return false
		}
		if ti.Handler == "soun" && !audioSampleEntryComplete(moovBytes, k) {
			return false
		}
		traks++
	}
	return traks > 0
}

func hasUnclosedMP4Box(b []byte, off, end int) bool {
	for off < end {
		if end-off < 8 {
			return true
		}
		raw := binary.BigEndian.Uint32(b[off : off+4])
		if raw == 0 {
			return true
		}
		typ := string(b[off+4 : off+8])
		hdr := 8
		size := int64(raw)
		if size == 1 {
			if end-off < 16 {
				return true
			}
			size = int64(binary.BigEndian.Uint64(b[off+8 : off+16]))
			hdr = 16
		}
		if size < int64(hdr) || size > int64(end-off) {
			return true
		}
		switch typ {
		case "moov", "trak", "edts", "mdia", "minf", "stbl", "mvex":
			if hasUnclosedMP4Box(b, off+hdr, off+int(size)) {
				return true
			}
		}
		off += int(size)
	}
	return false
}

func audioSampleEntryComplete(b []byte, trak mp4Box) bool {
	stsd, ok := path(b, trak, "mdia", "minf", "stbl", "stsd")
	if !ok || stsd.end-(stsd.start+stsd.hdr) < 16 {
		return false
	}
	entries, err := readBoxes(b, stsd.start+stsd.hdr+8, stsd.end)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		if e.end-e.start < 8 || binary.BigEndian.Uint32(b[e.start:e.start+4]) == 0 {
			return false
		}
		var want string
		switch e.typ {
		case "ec-3":
			want = "dec3"
		case "ac-3":
			want = "dac3"
		default:
			continue
		}
		p := e.payload(b)
		if len(p) < 28 {
			return false
		}
		childrenAt := 28
		switch binary.BigEndian.Uint16(p[8:]) {
		case 1:
			childrenAt += 16
		case 2:
			childrenAt += 36
		}
		if e.start+e.hdr+childrenAt > e.end || hasUnclosedMP4Box(b, e.start+e.hdr+childrenAt, e.end) {
			return false
		}
		kids, err := readBoxes(b, e.start+e.hdr+childrenAt, e.end)
		if err != nil {
			return false
		}
		have := false
		for _, k := range kids {
			if k.typ == want && k.end > k.start+k.hdr {
				have = true
				break
			}
		}
		if !have {
			return false
		}
	}
	return true
}

var defaultFMP4Ftyp = []byte{
	0, 0, 0, 28, 'f', 't', 'y', 'p',
	'i', 's', 'o', '5',
	0, 0, 2, 0,
	'i', 's', 'o', '5', 'i', 's', 'o', '6', 'm', 'p', '4', '1',
}

func writeReinitFile(initPath string, ftyp, moov []byte) error {
	if len(ftyp) == 0 {
		if existing, err := os.ReadFile(initPath); err == nil {
			top, _ := readBoxes(existing, 0, len(existing))
			for _, x := range top {
				if x.typ == "ftyp" && x.end <= len(existing) && binary.BigEndian.Uint32(existing[x.start:x.start+4]) != 0 {
					ftyp = existing[x.start:x.end]
					break
				}
			}
		}
	}
	if len(ftyp) == 0 {
		ftyp = defaultFMP4Ftyp
	}
	if err := os.MkdirAll(filepath.Dir(initPath), 0o755); err != nil {
		return err
	}
	tmp := initPath + ".reinit.tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := out.Write(ftyp); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := out.Write(moov); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, initPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func stripInBandInitBoxes(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	st, err := in.Stat()
	if err != nil {
		in.Close()
		return err
	}
	size := st.Size()
	tmp := path + ".strip.tmp"
	out, err := os.Create(tmp)
	if err != nil {
		in.Close()
		return err
	}
	fail := func(err error) error {
		in.Close()
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	var hdr [16]byte
	for off := int64(0); off < size; {
		if size-off < 8 {
			return fail(errShortBox)
		}
		if _, err := in.ReadAt(hdr[:8], off); err != nil {
			return fail(err)
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:]))
		typ := string(hdr[4:8])
		switch boxSize {
		case 1:
			if size-off < 16 {
				return fail(errShortBox)
			}
			if _, err := in.ReadAt(hdr[8:16], off+8); err != nil {
				return fail(err)
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:]))
		case 0:
			boxSize = size - off
		}
		if boxSize < 8 || boxSize > size-off {
			return fail(fmt.Errorf("fmp4: bad %q box in %s", typ, filepath.Base(path)))
		}
		if typ != "ftyp" && typ != "moov" {
			if _, err := io.Copy(out, io.NewSectionReader(in, off, boxSize)); err != nil {
				return fail(err)
			}
		}
		off += boxSize
	}
	// Close both handles before Rename for Windows compatibility.
	if err := in.Close(); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// isPreroll reports whether a run's first chunk c is media an earlier
// segment holds: it ends by the run's first segment, it starts before the
// end of the Matroska GOP a player continuing into the run already holds,
// or its GOP starts in an earlier segment that is already published (a
// restart continuing playback, where repeating the GOP would run the
// stream backwards). Otherwise it is kept, so the run's first segment
// starts on its keyframe. held is the published segment holding a preroll
// chunk's media (-1 when none or unknown). It takes s.mu.
func (s *Session) isPreroll(r *run, cr *chunkRun, c fmp4Chunk) (preroll bool, held int) {
	if !cr.heldRead {
		cr.heldRead = true
		s.heldMKV(r, cr)
	}
	slot := cr.sl.slotOf(c.start)
	s.mu.Lock()
	t := r.track
	if t < 0 || t >= len(s.done) {
		t = 0
	}
	if (r.edits != nil && r.edits.newClock) || s.fmp4Inits[clockScope{t, r.startSeg}].reset {
		s.mu.Unlock()
		// The new init needs its own opening GOP. An alias pointing into the
		// previous clock cannot provide that GOP.
		return c.end <= cr.startAt+cr.sl.tol, -1
	}
	held = -1
	if slot < r.startSeg && s.done[t][slot] && (s.emptyAliasSize() == 0 || s.coveringSegLocked(t, slot) >= 0) {
		held = slot
	}
	s.mu.Unlock()
	switch {
	case c.end <= cr.startAt+cr.sl.tol:
		return true, held
	case cr.heldOK && c.start <= cr.heldEnd:
		if held < 0 {
			held = cr.heldSeg
		}
		return true, held
	case c.start >= cr.startAt-cr.sl.tol:
		return false, -1
	}
	return held >= 0, held
}

// heldMKV is the latest published Matroska segment with media before
// run r's first segment, when a player continuing into the run holds it
// (every segment between is published: empty Clusters inside its GOP),
// and the presentation time of its last video frame. A copy restart's
// keyframes need not match the GOP that segment ends with: an open GOP's
// leading pictures are in the next segment, a release swap brings other
// keyframes, and a GOP longer than a segment runs past r's start. It
// takes s.mu.
func (s *Session) heldMKV(r *run, cr *chunkRun) {
	if cr.container != ContainerMatroska || cr.mkvVideo == 0 {
		return
	}
	s.mu.Lock()
	t := r.track
	if t < 0 || t >= len(s.done) {
		t = 0
	}
	k, path := r.startSeg-1, ""
	for ; k >= 0 && s.done[t][k]; k-- {
		p := s.trackSegPath(t, k)
		st, err := os.Stat(p)
		if err != nil {
			break
		}
		if st.Size() > emptyClusterSize {
			path = p
			break
		}
	}
	source := s.mkvSources[path]
	s.mu.Unlock()
	if path == "" {
		return
	}
	last, ok, err := mkvLastVideo(path, cr.mkvVideo)
	if err != nil || !ok {
		return
	}
	cr.heldOK, cr.heldSeg, cr.heldEnd, cr.heldSource = true, k, last, source
}

// mkvSource identifies the video stream a run writes: a copy of its input,
// or (each encode being its own) the run.
func mkvSource(r *run) string {
	if r.spec.Decision.VideoCopy {
		return "copy " + r.spec.Input
	}
	return fmt.Sprintf("run %d", r.seq)
}

// failChunkRun ends a chunked run whose output cannot be published as it
// is (a keyframe that needed splicing and could not be): nothing more of
// it is published, and it fails with err however ffmpeg exits, through
// the session's usual failure handling (a retry, then the input failure
// handler).
func (s *Session) failChunkRun(r *run, cr *chunkRun, path string, err error) {
	s.log.Warn("HLS run output unusable", "run", r.seq, "err", err)
	if path != "" {
		s.removals.remove(path)
	}
	cr.failed = true
	r.stderr.add(err.Error())
	s.mu.Lock()
	r.proc = failedProc{Process: r.proc, err: err}
	p := r.proc
	s.mu.Unlock()
	p.Stop()
	r.dvRunStop()
}

// failedProc is a run's process once its output is unusable.
type failedProc struct {
	Process
	err error
}

func (p failedProc) Err() error {
	<-p.Done()
	return p.err
}

// runVideoCodec is the video codec a run writes.
func runVideoCodec(s runSpec) string {
	if !s.Decision.VideoCopy {
		return s.Decision.VideoCodec
	}
	if v := s.Info.Video(); v != nil {
		return v.Codec
	}
	return ""
}

// chunkSeg is one segment a chunked run finished: assembled into file, or
// (alias >= 0) a copy of an earlier segment whose GOP spans this one too.
type chunkSeg struct {
	n     int
	file  string
	alias int
}

// collectChunks takes the chunks a chunked run listed since the last poll,
// regroups them into the plan's segments and publishes the finished ones.
func (s *Session) collectChunks(r *run, exited bool) {
	s.mu.Lock()
	skip := s.closed || (r.stopped && s.cur != r)
	stopped := r.stopped
	eof := !skip && exited && !stopped && r.proc.Err() == nil
	s.mu.Unlock()
	if skip {
		return
	}
	cr := r.chunks
	if cr.failed {
		return
	}
	if s.measuredMKV {
		s.collectMeasuredMatroska(r, exited, eof)
		return
	}
	var outs []slotOut
	p, err := r.readPlaylist(filepath.Join(r.spec.Dir, r.spec.Playlist), exited)
	if err == nil {
		for ; cr.next < len(p.entries); cr.next++ {
			e := p.entries[cr.next]
			path := filepath.Join(cr.dir, e.name)
			if cr.container == ContainerMatroska && !exited {
				// The segment muxer lists a chunk before closing its AVIO
				// buffer. Opening the following numbered file is the fence
				// that proves this chunk is closed. Unlike the HLS muxer,
				// ssegment does not publish chunks with temp_file+rename.
				n, ok := ParseSegmentName(e.name)
				if !ok {
					s.failChunkRun(r, cr, path, fmt.Errorf("transcode: invalid chunk name %q", e.name))
					return
				}
				if _, err := os.Stat(filepath.Join(cr.dir, fmt.Sprintf("%05d.mkv", n+1))); err != nil {
					break
				}
			}
			if cr.container == ContainerFMP4 {
				skipChunk, err := cr.prepareFMP4Chunk(path, r)
				if err != nil {
					if !exited && cr.retryParseErr(s.m.now(), s.chunkParseRetryWindow()) {
						break
					}
					s.failChunkRun(r, cr, path, fmt.Errorf("transcode: read chunk %s: %w", e.name, err))
					return
				}
				if skipChunk {
					s.removals.remove(path)
					cr.parseErrs = 0
					cr.reinitSkips++
					if cr.reinitSkips > maxReinitChunks {
						s.failChunkRun(r, cr, "", fmt.Errorf("transcode: fMP4 run wrote %d re-init chunks without media", cr.reinitSkips))
						return
					}
					continue
				}
			}
			if s.heldToClock(r) {
				if err := s.moveOntoRetained(r, path); err != nil {
					s.failChunkRun(r, cr, path, fmt.Errorf("transcode: %s on the retained clock: %w", e.name, err))
					return
				}
			}
			cr.requireVideoSamples = !cr.sl.started && r.spec.Decision.ToneMap && r.startSeg == s.startupSegment
			start, err := cr.chunkStartWithEdits(path, r.edits)
			if err != nil {
				// A transient read must not consume the playlist entry and
				// silently remove a GOP. Retry a bounded number of times
				// while the producer is alive; persistent parse errors and
				// unusable post-exit media take the normal failover path.
				if !exited && cr.retryParseErr(s.m.now(), s.chunkParseRetryWindow()) {
					break
				}
				s.failChunkRun(r, cr, path, fmt.Errorf("transcode: read chunk %s: %w", e.name, err))
				return
			}
			cr.parseErrs = 0
			cr.reinitSkips = 0
			c := fmp4Chunk{path: path, start: start, end: start + e.dur}
			if cr.needChunkEnd && cr.container == ContainerFMP4 {
				if end, ok, err := fmp4ChunkEnd(path, cr.fmp4Tracks); err == nil && ok && end > c.end {
					c.end = end
				}
				cr.needChunkEnd = false
			}
			if exited && cr.next == len(p.entries)-1 {
				switch cr.container {
				case ContainerMatroska:
					// ssegment cuts only on video keyframes and derives EXTINF
					// from the video reference stream. When audio outlasts the
					// video track at the end of a title, the final chunk carries
					// the remaining audio Clusters through the container's end.
					if end, ok, err := mkvChunkEnd(path); err == nil && ok && end > c.end {
						c.end = end
					}
				case ContainerFMP4:
					if end, ok, err := fmp4ChunkEnd(path, cr.fmp4Tracks); err == nil && ok && end > c.end {
						c.end = end
					}
				}
			}
			if !cr.sl.started {
				// A slow video filter can let fMP4 mux audio before it has
				// an encoded frame. Include that audio with the first video
				// chunk rather than advertising an audio-only opening.
				if cr.container == ContainerFMP4 && cr.audioOnlyChunk && cr.requireVideoSamples {
					if len(cr.sl.pending) >= maxReinitChunks {
						s.failChunkRun(r, cr, path, errors.New("transcode: tone-mapped opening contains no video"))
						return
					}
					cr.sl.pending = append(cr.sl.pending, c)
					continue
				}
				pre, held := s.isPreroll(r, cr, c)
				if pre {
					// The keyframe interval before the seek point a remux
					// restart reads first: an earlier segment's media.
					s.removals.remove(path)
					if held >= 0 {
						cr.prerollOK, cr.prerollSeg = true, held
					}
					continue
				}
				if cr.heldOK && cr.heldSource != mkvSource(r) && runVideoCodec(r.spec) == "hevc" {
					// A decoder continuing from the held segment goes on
					// into this keyframe from another stream.
					if _, err := mkvSpliceHEVC(path, cr.mkvVideo, cr.mkvNALLen); err != nil {
						s.failChunkRun(r, cr, path, fmt.Errorf("transcode: splice %s: %w", e.name, err))
						return
					}
				}
				if n := cr.sl.slotOf(c.start); n > cr.sl.startSeg && cr.prerollOK {
					// The preroll's GOP spans the run's first segments up
					// to this keyframe: they are inside it, as when the
					// GOP was first published.
					for k := cr.sl.startSeg; k < n; k++ {
						outs = append(outs, slotOut{n: k, alias: cr.prerollSeg})
					}
					cr.sl.startSeg, cr.sl.floor = n, n
				}
			}
			outs = append(outs, cr.sl.add(c)...)
		}
	}
	if exited && !stopped && cr.needReinit && !cr.reinitDone {
		s.failChunkRun(r, cr, "", errors.New("transcode: fMP4 run ended without a complete init"))
		return
	}
	if eof && !cr.sl.started && len(cr.sl.pending) > 0 {
		s.failChunkRun(r, cr, "", errors.New("transcode: tone-mapped opening contains no video"))
		return
	}
	if exited {
		outs = append(outs, cr.sl.flush(eof)...)
	}
	if len(outs) == 0 {
		return
	}
	ext := segmentExt(s.container)
	segs := make([]chunkSeg, 0, len(outs))
	for _, o := range outs {
		if o.alias >= 0 {
			segs = append(segs, chunkSeg{n: o.n, alias: o.alias})
			continue
		}
		file := filepath.Join(cr.dir, fmt.Sprintf("seg-%05d.%s", o.n, ext))
		if err := assembleChunks(file, s.container, o.chunks, s.removals.remove); err != nil {
			s.log.Warn("assemble HLS segment", "run", r.seq, "segment", o.n, "err", err)
			continue
		}
		if r.spec.Decision.VideoCopy && r.spec.Decision.ConvertDolbyVision {
			if err := s.convertDVSegment(r, file); err != nil {
				s.failChunkRun(r, cr, file, err)
				return
			}
		}
		if dvActive(r.spec.Decision) {
			ctx, cancel := s.dvStopContext()
			err := s.convertDVEncodedSegment(r, file, ctx)
			cancel()
			if err != nil {
				s.failChunkRun(r, cr, file, fmt.Errorf("Dolby Vision segment %d: %w", o.n, err))
				return
			}
		}
		if cr.tsBoundary != nil {
			s.mu.Lock()
			track := r.track
			if track < 0 || track >= len(s.done) {
				track = 0
			}
			publish := !s.closed && (!r.stopped || s.cur == r) && o.n >= r.startSeg && (r.planEnd <= 0 || o.n < r.planEnd) && !s.done[track][o.n]
			s.mu.Unlock()
			if publish {
				if err := cr.tsBoundary.mark(file); err != nil {
					s.failChunkRun(r, cr, file, fmt.Errorf("transcode: mark TS handoff: %w", err))
					return
				}
			}
		}
		segs = append(segs, chunkSeg{n: o.n, file: file, alias: -1})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || (r.stopped && s.cur != r) {
		return // the chunk directory goes with the run
	}
	t := r.track
	if t < 0 || t >= len(s.done) {
		t = 0
	}
	if err := s.noteInitLocked(r, t); err != nil {
		for _, sg := range segs {
			if sg.file != "" {
				s.removals.remove(sg.file)
			}
		}
		cr.failed = true
		s.failRunOutputLocked(r, err)
		return
	}
	changed := false
	done := s.done[t]
	for i, sg := range segs {
		n := sg.n
		if n < r.startSeg || (r.planEnd > 0 && n >= r.planEnd) {
			// Past this run's mode boundary: the next run redoes it in its
			// mode.
			if sg.file != "" {
				s.removals.remove(sg.file)
			}
			continue
		}
		dst := s.trackSegPath(t, n)
		switch {
		case done[n]:
			// An earlier run's copy is as good; the run still got here.
			if sg.file != "" {
				s.removals.remove(sg.file)
			}
		case sg.alias >= 0 && s.container == ContainerMatroska:
			// Plex's Matroska player joins fragments into one stream: a
			// repeated GOP would run its clock backwards. An empty Cluster
			// keeps the segment and the stream valid; a request that does
			// not continue the stream (a seek) is served the GOP instead
			// (Session.decodableMKVLocked).
			if os.WriteFile(dst, s.emptyFragmentLocked(t, n), 0o644) != nil {
				continue
			}
		case sg.alias >= 0 && s.container == ContainerFMP4 && !s.isDASH():
			// Native HLS fMP4 players (e.g. LG webOS GStreamer qtdemux)
			// feed fragments into one continuous ISO BMFF stream: repeating
			// the covering GOP's backward tfdt stalls playback in a resync
			// loop. Serve an empty fragment in order and the covering GOP
			// on a seek (Session.decodableMKVLocked).
			if os.WriteFile(dst, s.emptyFragmentLocked(t, n), 0o644) != nil {
				continue
			}
		case sg.alias >= 0:
			// Players that place media by timestamp get the GOP covering
			// the segment again (MPEG-TS, DASH).
			if !done[sg.alias] || linkOrCopy(s.trackSegPath(t, sg.alias), dst) != nil {
				continue
			}
		default:
			if os.Rename(sg.file, dst) != nil {
				s.removals.remove(sg.file)
				continue
			}
			if s.container == ContainerMatroska {
				if s.mkvSources == nil {
					s.mkvSources = map[string]string{}
				}
				s.mkvSources[dst] = mkvSource(r)
			}
		}
		if sg.alias < 0 && !done[n] {
			s.noteFirstFragmentLocked(r, t, n, dst)
		}
		done[n] = true
		r.produced++
		if n > r.maxDone {
			r.maxDone = n
		}
		if t == 0 && sg.alias < 0 {
			// Not an alias: its GOP's size over one segment would look
			// like a bitrate spike to the governor.
			s.noteSegSizeLocked(n, dst)
		}
		changed = true
		if !exited && s.leadOverLocked(r) {
			// One poll can list hundreds of segments once VideoToolbox is
			// ahead. Stop publishing at the throttle window when the run is
			// stopped so those files never become the only ones left on
			// disk. A run that is merely paused will resume with cr.next
			// and cr.sl already past this batch, so keep its assembled
			// segments rather than leaving an unpublished gap.
			s.throttleLocked()
			if r.stopped {
				for _, rest := range segs[i+1:] {
					if rest.file != "" {
						s.removals.remove(rest.file)
					}
				}
				break
			}
			if r.paused {
				r.pausedDone = r.maxDone
				if encSeg, ok := s.encoderSegLocked(r); ok && (!r.hasPausedLead || encSeg > r.pausedLead) {
					r.pausedLead, r.hasPausedLead = encSeg, true
				}
			}
		}
	}
	if changed {
		s.progressedLocked(r)
	}
}
