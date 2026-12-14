package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// FFmpeg's HLS muxer writes a moof followed by its mdat, with trun data
// offsets relative to moof. Leave the original decode and composition times,
// flags, and audio intact. Only video sample sizes, data offsets and NAL
// contents change.
type dvFragment struct {
	moof, mdat mp4Box
	tracks     []dvTraf
	runs       []*dvTrun // mdat order
}

type dvTraf struct {
	box  mp4Box
	runs []*dvTrun // trun box order
}

type dvTrun struct {
	box       mp4Box
	start     int
	end       int
	fields    int
	sizesAt   int
	stride    int
	version   byte
	flags     uint32
	defaultD  int64
	samples   []dvSample // video only
	newOffset int
}

type dvSample struct {
	size  int
	pts   int64    // presentation time in nanoseconds on the title clock
	dur   int64    // sample duration in nanoseconds
	units [][]byte // non-RPU NAL units
}

var errDVLayout = errors.New("unsupported Dolby Vision fMP4 fragment layout")

// parseDVFragment reads one moof+mdat pair. Video samples are parsed into NAL
// units; for copied streams every sample must carry an RPU, and its payload
// is appended to input in sample (decode) order. Encoded output has no RPU
// yet: rpuFor supplies the converted NAL for each sample's presentation time.
func parseDVFragment(data []byte, moof, mdat mp4Box, init dv81Init, input *bytes.Buffer, needRPU bool, onSample func(*dvSample, []byte) error) (dvFragment, int, error) {
	f := dvFragment{moof: moof, mdat: mdat}
	children, err := readBoxes(data, moof.start+moof.hdr, moof.end)
	if err != nil {
		return f, 0, err
	}
	for _, box := range children {
		if box.typ != "traf" {
			continue
		}
		traf := dvTraf{box: box}
		tfhd, ok := child(data, box, "tfhd")
		if !ok {
			return f, 0, errDVLayout
		}
		header := tfhd.payload(data)
		if len(header) < 8 {
			return f, 0, errDVLayout
		}
		flags := binary.BigEndian.Uint32(header)
		if flags&1 != 0 {
			return f, 0, errDVLayout // no absolute base_data_offset
		}
		trackID := binary.BigEndian.Uint32(header[4:])
		video := trackID == init.track
		var defaultSize, defaultDur uint32
		at := 8
		if flags&2 != 0 {
			at += 4
		}
		if flags&8 != 0 {
			if len(header) < at+4 {
				return f, 0, errShortBox
			}
			defaultDur = binary.BigEndian.Uint32(header[at:])
			at += 4
		}
		if flags&0x10 != 0 {
			if len(header) < at+4 {
				return f, 0, errShortBox
			}
			defaultSize = binary.BigEndian.Uint32(header[at:])
			at += 4
		}
		var base int64
		if tfdt, ok := child(data, box, "tfdt"); ok {
			p := tfdt.payload(data)
			if len(p) >= 8 {
				if p[0] == 1 && len(p) >= 12 {
					base = int64(binary.BigEndian.Uint64(p[4:]))
				} else {
					base = int64(binary.BigEndian.Uint32(p[4:]))
				}
			}
		}
		kids, err := readBoxes(data, box.start+box.hdr, box.end)
		if err != nil {
			return f, 0, err
		}
		for _, trun := range kids {
			switch trun.typ {
			case "trun":
				r, err := parseDVTrun(data, moof, mdat, trun, video, defaultSize, defaultDur, base, init)
				if err != nil {
					return f, 0, err
				}
				traf.runs = append(traf.runs, r)
				f.runs = append(f.runs, r)
			case "saio", "saiz", "senc":
				return f, 0, errDVLayout // encrypted samples or auxiliary offsets
			}
		}
		f.tracks = append(f.tracks, traf)
	}
	sort.SliceStable(f.runs, func(i, j int) bool { return f.runs[i].start < f.runs[j].start })
	end := mdat.start + mdat.hdr
	count := 0
	for _, r := range f.runs {
		if r.start < end {
			return f, 0, errDVLayout
		}
		end = r.end
		at := r.start
		for i := range r.samples {
			sample := &r.samples[i]
			parsed, rpu, err := extractDVSample(data[at:at+sample.size], init.nalLength, input)
			if err != nil {
				return f, 0, err
			}
			sample.units = parsed
			if needRPU {
				if rpu == nil {
					return f, 0, errors.New("Dolby Vision video sample has no RPU")
				}
				input.Write(rpuStart)
				input.Write(rpu)
			}
			if onSample != nil {
				if err := onSample(sample, rpu); err != nil {
					return f, 0, err
				}
			}
			at += sample.size
			count++
		}
	}
	return f, count, nil
}

func parseDVTrun(data []byte, moof, mdat, box mp4Box, video bool, defaultSize, defaultDur uint32, base int64, init dv81Init) (*dvTrun, error) {
	p := box.payload(data)
	if len(p) < 12 || p[3]&1 == 0 {
		return nil, errDVLayout
	}
	start := moof.start + int(int32(binary.BigEndian.Uint32(p[8:])))
	n := int(binary.BigEndian.Uint32(p[4:]))
	flags := binary.BigEndian.Uint32(p)
	fields, stride := 12, 0
	if flags&4 != 0 {
		fields += 4
	}
	for _, mask := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&mask != 0 {
			stride += 4
		}
	}
	if start < mdat.start+mdat.hdr || start > mdat.end || n > min(1<<20, mdat.end-start) || fields+n*stride != len(p) {
		return nil, errDVLayout
	}
	durAt := fields
	sizeAt := fields
	if flags&0x100 != 0 {
		sizeAt += 4
	}
	ctoAt := sizeAt
	if flags&0x200 != 0 {
		ctoAt += 4
	}
	if flags&0x400 != 0 {
		ctoAt += 4
	}
	r := &dvTrun{box: box, start: start, end: start, fields: fields, sizesAt: sizeAt, stride: stride, version: p[0], flags: flags, defaultD: int64(defaultDur)}
	dts := base
	scale := init.timescale
	if scale == 0 {
		return nil, errDVLayout
	}
	toNS := func(ticks int64) int64 {
		return ticks * int64(time.Second) / int64(scale)
	}
	for i := 0; i < n; i++ {
		dur := int64(defaultDur)
		if flags&0x100 != 0 {
			dur = int64(binary.BigEndian.Uint32(p[durAt+i*stride:]))
		}
		size := int(defaultSize)
		if flags&0x200 != 0 {
			size = int(binary.BigEndian.Uint32(p[sizeAt+i*stride:]))
		}
		var cto int64
		if flags&0x800 != 0 {
			v := binary.BigEndian.Uint32(p[ctoAt+i*stride:])
			if p[0] == 0 {
				cto = int64(v)
			} else {
				cto = int64(int32(v))
			}
		}
		if size < 1 || size > mdat.end-r.end {
			return nil, errDVLayout
		}
		if video {
			r.samples = append(r.samples, dvSample{size: size, pts: toNS(dts + cto - init.editShift), dur: toNS(dur)})
		}
		dts += dur
		r.end += size
	}
	return r, nil
}

// extractDVSample splits a video sample into its non-RPU NAL units, dropping
// any existing RPU/enhancement-layer NALs. It returns the RPU payload (without
// the 2-byte HEVC NAL header) when present.
func extractDVSample(data []byte, nalLength int, input *bytes.Buffer) (units [][]byte, rpu []byte, err error) {
	for len(data) >= nalLength {
		var size int
		for _, b := range data[:nalLength] {
			size = size<<8 | int(b)
		}
		if size < 2 || size > len(data)-nalLength {
			return nil, nil, errDVLayout
		}
		nal := data[nalLength : nalLength+size]
		switch nal[0] >> 1 & 63 {
		case 62:
			if rpu != nil {
				return nil, nil, errors.New("Dolby Vision video sample has multiple RPUs")
			}
			if len(nal) < 4 {
				return nil, nil, errDVLayout
			}
			rpu = nal[2:]
		case 63: // encapsulated enhancement-layer NAL
		default:
			units = append(units, nal)
		}
		data = data[nalLength+size:]
	}
	if len(data) != 0 {
		return nil, nil, errDVLayout
	}
	return units, rpu, nil
}

// appendDVUnit appends a NAL unit to a sample's units without a length
// prefix; writeDVSample adds the length prefix for the target sample entry.
func appendDVUnit(sample *dvSample, nal []byte) error {
	if len(nal) < 2 {
		return errors.New("invalid Dolby Vision RPU NAL")
	}
	sample.units = append(sample.units, nal)
	return nil
}

func writeDVSample(out *bytes.Buffer, sample *dvSample, n int, rpu []byte) error {
	var length [4]byte
	start := out.Len()
	write := func(unit []byte) error {
		if uint64(len(unit)) >= uint64(1)<<(n*8) {
			return errDVLayout
		}
		binary.BigEndian.PutUint32(length[:], uint32(len(unit)))
		out.Write(length[4-n:])
		out.Write(unit)
		return nil
	}
	for _, unit := range sample.units {
		if err := write(unit); err != nil {
			return err
		}
	}
	if rpu != nil {
		if err := write(rpu); err != nil {
			return err
		}
	}
	sample.size = out.Len() - start
	return nil
}

// rewriteDVFragment rebuilds the moof and mdat with updated sample sizes and
// data offsets. rpuFor returns the RPU NAL to append to each video sample (or
// nil to leave it out).
func rewriteDVFragment(out io.Writer, data []byte, f dvFragment, n int, rpuFor func(*dvSample) ([]byte, error)) error {
	var payload bytes.Buffer
	at := f.mdat.start + f.mdat.hdr
	for _, r := range f.runs {
		payload.Write(data[at:r.start])
		r.newOffset = payload.Len()
		if len(r.samples) == 0 {
			payload.Write(data[r.start:r.end])
		} else {
			for i := range r.samples {
				var rpu []byte
				if rpuFor != nil {
					var err error
					rpu, err = rpuFor(&r.samples[i])
					if err != nil {
						return err
					}
				}
				if err := writeDVSample(&payload, &r.samples[i], n, rpu); err != nil {
					return err
				}
			}
		}
		at = r.end
	}
	payload.Write(data[at:f.mdat.end])

	// Make sample sizes explicit even when FFmpeg used tfhd's default size
	// for every sample. The extra trun fields also shift the start of mdat.
	moofSize := f.moof.end - f.moof.start
	for _, r := range f.runs {
		if r.box.payload(data)[2]&2 == 0 {
			moofSize += 4 * len(r.samples)
		}
	}
	var moof bytes.Buffer
	at = f.moof.start + f.moof.hdr
	for _, t := range f.tracks {
		moof.Write(data[at:t.box.start])
		var traf bytes.Buffer
		at = t.box.start + t.box.hdr
		for _, r := range t.runs {
			traf.Write(data[at:r.box.start])
			p := r.box.payload(data)
			var trun bytes.Buffer
			trun.Write(p[:12])
			if len(r.samples) == 0 {
				trun.Write(p[12:])
			} else {
				hadSizes := p[2]&2 != 0
				trun.Write(p[12:r.fields])
				for i, sample := range r.samples {
					row := r.fields + i*r.stride
					pos := r.sizesAt + i*r.stride
					trun.Write(p[row:pos])
					var size [4]byte
					binary.BigEndian.PutUint32(size[:], uint32(sample.size))
					trun.Write(size[:])
					if hadSizes {
						pos += 4
					}
					trun.Write(p[pos : row+r.stride])
				}
				trun.Bytes()[2] |= 2
			}
			binary.BigEndian.PutUint32(trun.Bytes()[8:], uint32(moofSize+8+r.newOffset))
			traf.Write(makeMP4Box("trun", trun.Bytes()))
			at = r.box.end
		}
		traf.Write(data[at:t.box.end])
		moof.Write(makeMP4Box("traf", traf.Bytes()))
		at = t.box.end
	}
	moof.Write(data[at:f.moof.end])
	if moof.Len()+8 != moofSize {
		return errDVLayout
	}
	if _, err := out.Write(makeMP4Box("moof", moof.Bytes())); err != nil {
		return err
	}
	var header [8]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(header)+payload.Len()))
	copy(header[4:], "mdat")
	if _, err := out.Write(header[:]); err != nil {
		return err
	}
	_, err := payload.WriteTo(out)
	return err
}

// splitDVSegment parses a complete HLS media segment into its top-level boxes
// and moof+mdat fragments.
type dvParsedSegment struct {
	data      []byte
	boxes     []mp4Box
	fragments []dvFragment
}

func parseDVSegment(path string) (dvParsedSegment, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return dvParsedSegment{}, err
	}
	if stat.Size() > maxDVSegment {
		return dvParsedSegment{}, errors.New("Dolby Vision segment is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return dvParsedSegment{}, err
	}
	boxes, err := readBoxes(data, 0, len(data))
	if err != nil {
		return dvParsedSegment{}, err
	}
	return dvParsedSegment{data: data, boxes: boxes}, nil
}

// convertDV81Segment rewrites the RPUs of copied HEVC packets in an HLS fMP4
// segment as profile 8.1 and drops the enhancement layer.
func convertDV81Segment(ctx context.Context, runner Runner, tool, path string, init dv81Init) error {
	seg, err := parseDVSegment(path)
	if err != nil {
		return err
	}
	data, boxes := seg.data, seg.boxes
	var input bytes.Buffer
	var fragments []dvFragment
	count := 0
	for i := 0; i < len(boxes); i++ {
		switch boxes[i].typ {
		case "styp", "sidx", "free", "skip":
		case "moof":
			if i+1 == len(boxes) || boxes[i+1].typ != "mdat" {
				return errDVLayout
			}
			f, n, err := parseDVFragment(data, boxes[i], boxes[i+1], init, &input, true, nil)
			if err != nil {
				return err
			}
			fragments = append(fragments, f)
			count += n
			i++
		default:
			return fmt.Errorf("%w: %s", errDVLayout, boxes[i].typ)
		}
	}
	if len(fragments) == 0 {
		return errDVLayout
	}
	if count == 0 {
		return nil // audio-only lead-in or tail
	}
	rpus, err := convertRPUs(ctx, runner, tool, filepath.Dir(path), input.Bytes(), count)
	if err != nil {
		return err
	}
	remaining := rpus
	return replaceDVFile(path, func(out io.Writer) error {
		for _, box := range boxes {
			if box.typ == "styp" {
				if _, err := out.Write(data[box.start:box.end]); err != nil {
					return err
				}
				break
			}
		}
		for _, f := range fragments {
			// HLS addresses complete files. The original sidx's byte ranges
			// would point at the old sample data, so omit that optional index.
			var err error
			remaining, err = rewriteCopyFragment(out, data, f, init.nalLength, remaining)
			if err != nil {
				return err
			}
		}
		if len(remaining) != 0 {
			return errors.New("Dolby Vision metadata count does not match samples")
		}
		return nil
	})
}

// rewriteCopyFragment rewrites one copied fragment using rpus in sample order.
// Its RPU list is already in sample (decode) order, matching how the copied
// packets were read.
func rewriteCopyFragment(out io.Writer, data []byte, f dvFragment, n int, rpus [][]byte) ([][]byte, error) {
	index := 0
	err := rewriteDVFragment(out, data, f, n, func(*dvSample) ([]byte, error) {
		if index >= len(rpus) {
			return nil, errors.New("Dolby Vision metadata count does not match samples")
		}
		next := rpus[index]
		index++
		return next, nil
	})
	return rpus[index:], err
}
