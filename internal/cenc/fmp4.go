package cenc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"
)

const (
	maxFMP4Samples      = 1_000_000
	defaultFMP4MaxBytes = int64(16 << 20)
	defaultFMP4MaxRange = int64(2 << 20)
	maxFMP4Ranges       = 128
)

type FMP4TrackInfo struct {
	TrackID         uint32  `json:"trackId"`
	Kind            string  `json:"kind"`
	Codec           string  `json:"codec"`
	Timescale       uint32  `json:"timescale"`
	DurationSeconds float64 `json:"durationSeconds"`
	SampleCount     int     `json:"sampleCount"`
	GOPCount        int     `json:"gopCount,omitempty"`
}

type FMP4GOPInfo struct {
	Index    int     `json:"index"`
	StartSec float64 `json:"startSec"`
	EndSec   float64 `json:"endSec"`
}

type FMP4Info struct {
	DurationSeconds          float64        `json:"durationSeconds"`
	VideoCodec                string         `json:"videoCodec"`
	AudioCodec                string         `json:"audioCodec"`
	VideoTrackID              uint32         `json:"videoTrackId"`
	AudioTrackID              uint32         `json:"audioTrackId"`
	VideoTimescale             uint32         `json:"videoTimescale"`
	AudioTimescale             uint32         `json:"audioTimescale"`
	AudioEditOffsetSeconds     float64        `json:"audioEditOffsetSeconds"`
	AudioRollDistance          int            `json:"audioRollDistance"`
	GOPCount                   int            `json:"gopCount"`
	GOPs                       []FMP4GOPInfo  `json:"gops,omitempty"`
	Tracks                     []FMP4TrackInfo `json:"tracks"`
}

type FMP4InitSegments struct {
	Info      FMP4Info `json:"info"`
	VideoInit []byte   `json:"videoInit"`
	AudioInit []byte   `json:"audioInit"`
}

type FMP4GopSegments struct {
	VideoSegment []byte  `json:"videoSegment"`
	AudioSegment []byte  `json:"audioSegment"`
	StartSec     float64 `json:"startSec"`
	EndSec       float64 `json:"endSec"`
	VideoSamples int     `json:"videoSamples"`
	AudioSamples int     `json:"audioSamples"`
	RangeRequests int    `json:"rangeRequests"`
	RangeBytes   int64   `json:"rangeBytes"`
}

type fmp4Sample struct {
	offset       int64
	size         uint32
	duration     uint32
	composition  int32
	decodeTime   uint64
	sync         bool
	groupIndex   uint32
	data         []byte
}

type fmp4Track struct {
	id             uint32
	trakAt         int
	timescale      uint32
	kind           string
	codec          string
	trak           *box
	stbl           *box
	samples        []fmp4Sample
	gopStarts      []int
	rollDistances  map[uint32]int16
	editOffset     int64
}

func (l *Layout) FMP4Metadata() (FMP4Info, error) {
	tracks, err := l.parseFMP4Tracks()
	if err != nil {
		return FMP4Info{}, err
	}
	return buildFMP4Info(tracks), nil
}

func (l *Layout) BuildFMP4InitSegments() (FMP4InitSegments, error) {
	tracks, err := l.parseFMP4Tracks()
	if err != nil {
		return FMP4InitSegments{}, err
	}
	video, audio := pickFMP4Tracks(tracks)
	if video == nil || audio == nil {
		return FMP4InitSegments{}, fmt.Errorf("%w: Route B B1 requires both video and audio tracks", ErrBadMP4)
	}
	l.fmp4Mu.Lock()
	normalizedMoov := append([]byte(nil), l.fmp4Moov...)
	l.fmp4Mu.Unlock()
	if len(normalizedMoov) == 0 {
		return FMP4InitSegments{}, fmt.Errorf("%w: normalized fMP4 moov is unavailable", ErrBadMP4)
	}
	info := buildFMP4Info(tracks)
	videoInit, err := buildFMP4Init(normalizedMoov, video)
	if err != nil {
		return FMP4InitSegments{}, err
	}
	audioInit, err := buildFMP4Init(normalizedMoov, audio)
	if err != nil {
		return FMP4InitSegments{}, err
	}
	return FMP4InitSegments{Info: info, VideoInit: videoInit, AudioInit: audioInit}, nil
}

// BuildFMP4GopSegments fetches only the samples required for a video GOP and
// its corresponding audio presentation interval, decrypts the fetched bytes
// in place, then writes independent single-track MSE media segments.
func (l *Layout) BuildFMP4GopSegments(gopIndex int, fetch Fetch) (FMP4GopSegments, error) {
	if l == nil || fetch == nil { return FMP4GopSegments{}, fmt.Errorf("%w: missing layout or Range reader", ErrBadMP4) }
	tracks, err := l.parseFMP4Tracks()
	if err != nil { return FMP4GopSegments{}, err }
	video, audio := pickFMP4Tracks(tracks)
	if video == nil || audio == nil { return FMP4GopSegments{}, fmt.Errorf("%w: B1 requires one video and one audio track", ErrBadMP4) }
	if gopIndex < 0 || gopIndex >= len(video.gopStarts) { return FMP4GopSegments{}, fmt.Errorf("%w: GOP index out of range", ErrBadMP4) }
	vStart := video.gopStarts[gopIndex]
	vEnd := len(video.samples)
	if gopIndex+1 < len(video.gopStarts) { vEnd = video.gopStarts[gopIndex+1] }
	if vStart < 0 || vStart >= vEnd || vEnd > len(video.samples) { return FMP4GopSegments{}, fmt.Errorf("%w: invalid GOP sample window", ErrBadMP4) }
	startTicks, endTicks := gopPresentationWindow(video.samples, vStart, vEnd)
	startTicks = applyFMP4EditOffset(startTicks, video.editOffset)
	endTicks = applyFMP4EditOffset(endTicks, video.editOffset)
	if endTicks < startTicks {
		endTicks = startTicks
	}
	startSec := float64(startTicks) / float64(video.timescale)
	endSec := float64(endTicks) / float64(video.timescale)
	if endSec <= startSec { return FMP4GopSegments{}, fmt.Errorf("%w: non-positive GOP duration", ErrBadMP4) }
	videoIndices := make([]int, 0, vEnd-vStart)
	for i := vStart; i < vEnd; i++ { videoIndices = append(videoIndices, i) }
	audioIndices := selectAudioSamples(audio, startSec, endSec, gopIndex, gopIndex == len(video.gopStarts)-1)
	if len(audioIndices) == 0 {
		lastAudio := audio.samples[len(audio.samples)-1]
		audioEndSec := (float64(lastAudio.decodeTime) + float64(lastAudio.duration) - float64(audio.editOffset)) / float64(audio.timescale)
		if startSec < audioEndSec-0.05 { return FMP4GopSegments{}, fmt.Errorf("%w: no audio samples overlap GOP", ErrBadMP4) }
	}
	refs := make([]fmp4SampleRef, 0, len(videoIndices)+len(audioIndices))
	for _, i := range videoIndices { refs = append(refs, fmp4SampleRef{track:video,index:i}) }
	for _, i := range audioIndices { refs = append(refs, fmp4SampleRef{track:audio,index:i}) }
	payloads, requests, bytesRead, err := l.fetchAndDecryptSamples(refs, fetch)
	if err != nil { return FMP4GopSegments{}, err }
	defer func() { for _, data := range payloads { for i := range data { data[i] = 0 } } }()
	videoData, err := buildFMP4TrackFragment(video, videoIndices, payloads, uint32(gopIndex+1))
	if err != nil { return FMP4GopSegments{}, err }
	var audioData []byte
	if len(audioIndices) > 0 {
		audioData, err = buildFMP4TrackFragment(audio, audioIndices, payloads, uint32(gopIndex+1))
		if err != nil { return FMP4GopSegments{}, err }
	}
	return FMP4GopSegments{
		VideoSegment:videoData, AudioSegment:audioData, StartSec:startSec, EndSec:endSec,
		VideoSamples:len(videoIndices), AudioSamples:len(audioIndices), RangeRequests:requests, RangeBytes:bytesRead,
	}, nil
}

type fmp4SampleRef struct {
	track *fmp4Track
	index int
}

type fmp4RangeGroup struct {
	start int64
	end   int64
	refs  []fmp4SampleRef
}

func (l *Layout) fetchAndDecryptSamples(refs []fmp4SampleRef, fetch Fetch) (map[fmp4SampleRef][]byte, int, int64, error) {
	const maxGap = int64(16 << 10)
	ordered := append([]fmp4SampleRef(nil), refs...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].track.samples[ordered[i].index].offset < ordered[j].track.samples[ordered[j].index].offset })
	groups := make([]fmp4RangeGroup, 0)
	for _, ref := range ordered {
		s := ref.track.samples[ref.index]
		if s.offset < 0 || int64(s.size) <= 0 || int64(s.size) > math.MaxInt64-s.offset { return nil, 0, 0, fmt.Errorf("%w: sample offset or size invalid", ErrBadMP4) }
		end := s.offset + int64(s.size)
		if len(groups) > 0 {
			last := &groups[len(groups)-1]
			gap := s.offset - last.end
			if gap >= 0 && gap <= maxGap && end-last.start <= defaultFMP4MaxRange {
				last.end = end; last.refs = append(last.refs, ref); continue
			}
			if s.offset < last.end { last.end = max64(last.end, end); last.refs = append(last.refs, ref); continue }
		}
		groups = append(groups, fmp4RangeGroup{start:s.offset,end:end,refs:[]fmp4SampleRef{ref}})
	}
	if len(groups) > maxFMP4Ranges { return nil, 0, 0, fmt.Errorf("cenc: GOP requires %d Range requests; limit is %d", len(groups), maxFMP4Ranges) }
	var total int64
	for _, group := range groups {
		n := group.end-group.start
		if n <= 0 || n > defaultFMP4MaxRange || n > defaultFMP4MaxBytes-total { return nil, 0, 0, errors.New("cenc: GOP Range byte budget exceeded") }
		total += n
	}
	payloads := make(map[fmp4SampleRef][]byte, len(refs))
	clearPayloads := func() { for _, data := range payloads { for i := range data { data[i] = 0 } } }
	for _, group := range groups {
		buf, err := fetch(group.start, group.end-group.start)
		if err != nil { clearPayloads(); return nil, 0, 0, fmt.Errorf("cenc: fetch GOP Range: %w", err) }
		if int64(len(buf)) != group.end-group.start {
			for i := range buf { buf[i] = 0 }; clearPayloads()
			return nil, 0, 0, fmt.Errorf("%w: short GOP Range response", ErrBadMP4)
		}
		l.Decrypt(buf, group.start)
		for _, ref := range group.refs {
			s := ref.track.samples[ref.index]; at := s.offset-group.start; end := at+int64(s.size)
			if at < 0 || end > int64(len(buf)) {
				for i := range buf { buf[i] = 0 }; clearPayloads()
				return nil, 0, 0, fmt.Errorf("%w: sample falls outside fetched Range", ErrBadMP4)
			}
			payloads[ref] = append([]byte(nil), buf[at:end]...)
		}
		for i := range buf { buf[i] = 0 }
	}
	return payloads, len(groups), total, nil
}

func presentationTicks(s fmp4Sample) int64 {
	if s.decodeTime > math.MaxInt64 { return math.MaxInt64 }
	base := int64(s.decodeTime)
	if s.composition > 0 && base > math.MaxInt64-int64(s.composition) { return math.MaxInt64 }
	return base + int64(s.composition)
}

func presentationEndTicks(s fmp4Sample) int64 {
	pts := presentationTicks(s)
	duration := int64(s.duration)
	if pts > math.MaxInt64-duration {
		return math.MaxInt64
	}
	return pts + duration
}

// gopPresentationWindow is derived only from samples owned by [vStart, vEnd).
// The next GOP's sync-sample PTS can be later than its following reordered B
// frames, so it is not a valid end timestamp for the preceding GOP.
func gopPresentationWindow(samples []fmp4Sample, vStart, vEnd int) (int64, int64) {
	if vStart < 0 || vStart >= vEnd || vEnd > len(samples) {
		return 0, 0
	}
	minStart := presentationTicks(samples[vStart])
	maxEnd := presentationEndTicks(samples[vStart])
	for i := vStart + 1; i < vEnd; i++ {
		pts := presentationTicks(samples[i])
		if pts < minStart {
			minStart = pts
		}
		if sampleEnd := presentationEndTicks(samples[i]); sampleEnd > maxEnd {
			maxEnd = sampleEnd
		}
	}
	if minStart < 0 {
		minStart = 0
	}
	if maxEnd < minStart {
		maxEnd = minStart
	}
	return minStart, maxEnd
}

func applyFMP4EditOffset(ticks, editOffset int64) int64 {
	if ticks < 0 {
		ticks = 0
	}
	if editOffset <= 0 {
		return ticks
	}
	if ticks <= editOffset {
		return 0
	}
	return ticks - editOffset
}

func selectAudioSamples(track *fmp4Track, startSec, endSec float64, gopIndex int, isLastGop bool) []int {
	if track == nil || track.timescale == 0 || len(track.samples) == 0 { return nil }
	presentationSeconds := func(index int) float64 {
		return (float64(track.samples[index].decodeTime)-float64(track.editOffset))/float64(track.timescale)
	}
	start := 0
	for start < len(track.samples) { if presentationSeconds(start) >= startSec { break }; start++ }
	if gopIndex > 0 && start < len(track.samples) {
		distance := int(track.rollDistances[track.samples[start].groupIndex])
		if distance < 0 { start = maxInt(0, start+distance) }
	}
	end := start
	if isLastGop { end = len(track.samples) } else {
		for end < len(track.samples) { if presentationSeconds(end) >= endSec { break }; end++ }
	}
	if gopIndex == 0 { start = 0 }
	if end > len(track.samples) { end = len(track.samples) }
	if end <= start { return nil }
	out := make([]int, 0, end-start)
	for i := start; i < end; i++ { out = append(out, i) }
	return out
}

func (l *Layout) parseFMP4Tracks() ([]*fmp4Track, error) {
	if l == nil {
		return nil, fmt.Errorf("%w: missing moov", ErrBadMP4)
	}
	l.fmp4Mu.Lock()
	defer l.fmp4Mu.Unlock()
	if len(l.fmp4Tracks) > 0 {
		return l.fmp4Tracks, nil
	}

	// Normalize codec metadata on a private copy; Layout.moov stays immutable
	// for the concurrent proxy Decrypt path.
	l.moovMu.RLock()
	moov := append([]byte(nil), l.moov...)
	l.moovMu.RUnlock()
	if len(moov) < 8 {
		return nil, fmt.Errorf("%w: missing moov", ErrBadMP4)
	}
	normalizeHEVCLevels(moov)
	l.fmp4Moov = moov
	root, ok := parseBox(moov, 0, len(moov))
	if !ok || root.typ != "moov" {
		return nil, fmt.Errorf("%w: malformed moov", ErrBadMP4)
	}
	out := make([]*fmp4Track, 0, 2)
	for _, trak := range root.children(0) {
		if trak.typ != "trak" {
			continue
		}
		track, err := parseFMP4Track(trak)
		if err != nil {
			return nil, err
		}
		if track != nil {
			out = append(out, track)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no supported audio/video tracks in moov", ErrBadMP4)
	}
	l.fmp4Tracks = out
	return out, nil
}

func parseFMP4Track(trak *box) (*fmp4Track,error) {
	tkhd:=trak.find("tkhd")
	mdia:=trak.find("mdia")
	if tkhd==nil||mdia==nil{return nil,nil}
	mdhd:=mdia.find("mdhd")
	hdlr:=mdia.find("hdlr")
	minf:=mdia.find("minf")
	if mdhd==nil||hdlr==nil||minf==nil{return nil,fmt.Errorf("%w: track metadata incomplete",ErrBadMP4)}
	id,ok:=trackIDFromTkhd(tkhd)
	if !ok||id==0{return nil,fmt.Errorf("%w: invalid track ID",ErrBadMP4)}
	timescale,ok:=timescaleFromMdhd(mdhd)
	if !ok||timescale==0{return nil,fmt.Errorf("%w: invalid track timescale",ErrBadMP4)}
	if hdlr.bodyCount()<12{return nil,fmt.Errorf("%w: short hdlr",ErrBadMP4)}
	kind:=fourCC(hdlr.buf[hdlr.bodyAt+8:hdlr.bodyAt+12])
	if kind!="vide"&&kind!="soun"{return nil,nil}
	stbl:=minf.find("stbl")
	if stbl==nil{return nil,fmt.Errorf("%w: track sample table missing",ErrBadMP4)}
	stsd:=stbl.find("stsd")
	if stsd==nil||stsd.bodyCount()<8{return nil,fmt.Errorf("%w: sample description missing",ErrBadMP4)}
	entry,ok:=parseBox(stsd.buf,stsd.bodyAt+8,stsd.end)
	if !ok{return nil,fmt.Errorf("%w: invalid sample entry",ErrBadMP4)}
	codec,err:=fmp4CodecString(entry)
	if err!=nil{return nil,err}
	t:=&fmp4Track{id:uint32(id),trakAt:trak.at,timescale:uint32(timescale),kind:kind,codec:codec,trak:trak,stbl:stbl,rollDistances:make(map[uint32]int16)}
	if err:=parseFMP4Samples(t);err!=nil{return nil,err}
	if kind=="vide" {
		for i,s:=range t.samples {if s.sync{t.gopStarts=append(t.gopStarts,i)}}
		if len(t.gopStarts)==0{return nil,fmt.Errorf("%w: video track has no random access sample",ErrBadMP4)}
	}
	t.editOffset=parseEditMediaTime(trak,timescale)
	return t,nil
}

func trackIDFromTkhd(b *box)(int64,bool){
	if b.bodyCount()<16{return 0,false}
	if b.buf[b.bodyAt]==1 {
		if b.bodyCount()<24{return 0,false}
		return be32(b.buf,b.bodyAt+20),true
	}
	return be32(b.buf,b.bodyAt+12),true
}
func timescaleFromMdhd(b *box)(int64,bool){
	if b.bodyCount()<16{return 0,false}
	if b.buf[b.bodyAt]==1 {
		if b.bodyCount()<24{return 0,false}
		return be32(b.buf,b.bodyAt+20),true
	}
	return be32(b.buf,b.bodyAt+12),true
}

func parseFMP4Samples(t *fmp4Track) error {
	stsz:=t.stbl.find("stsz")
	stsc:=t.stbl.find("stsc")
	stts:=t.stbl.find("stts")
	stco:=t.stbl.find("stco")
	if stco==nil{stco=t.stbl.find("co64")}
	if stsz==nil||stsc==nil||stts==nil||stco==nil{return fmt.Errorf("%w: required sample table box missing",ErrBadMP4)}
	sizes,err:=parseSTSZ(stsz);if err!=nil{return err}
	durations,err:=parseSTTS(stts,len(sizes));if err!=nil{return err}
	composition,err:=parseCTTS(t.stbl.find("ctts"),len(sizes));if err!=nil{return err}
	chunkOffsets,err:=parseChunkOffsets(stco);if err!=nil{return err}
	chunks,err:=parseSTSC(stsc);if err!=nil{return err}
	offsets,err:=mapSampleOffsets(sizes,chunks,chunkOffsets);if err!=nil{return err}
	syncSamples,hasSTSS,err:=parseSTSS(t.stbl.find("stss"),len(sizes));if err!=nil{return err}
	groupIndexes,distances:=parseRollGroups(t.stbl,len(sizes))
	for idx,distance:=range distances{t.rollDistances[idx]=distance}
	t.samples=make([]fmp4Sample,len(sizes))
	var dts uint64
	for i:=range sizes{
		sync:=!hasSTSS||syncSamples[i]
		t.samples[i]=fmp4Sample{offset:offsets[i],size:sizes[i],duration:durations[i],composition:composition[i],decodeTime:dts,sync:sync,groupIndex:groupIndexes[i]}
		if math.MaxUint64-dts<uint64(durations[i]){return fmt.Errorf("%w: decode timestamp overflow",ErrBadMP4)}
		dts+=uint64(durations[i])
	}
	if len(t.samples)==0{return fmt.Errorf("%w: empty track",ErrBadMP4)}
	return nil
}

func parseSTSZ(b *box)([]uint32,error){
	if b==nil||b.bodyCount()<12{return nil,fmt.Errorf("%w: bad stsz",ErrBadMP4)}
	fixed:=uint32(be32(b.buf,b.bodyAt+4));count:=be32(b.buf,b.bodyAt+8)
	if count<1||count>maxFMP4Samples{return nil,fmt.Errorf("%w: invalid stsz sample count",ErrBadMP4)}
	out:=make([]uint32,int(count))
	for i:=range out{
		v:=fixed
		if fixed==0{
			at:=b.bodyAt+12+4*i
			if at+4>b.end{return nil,fmt.Errorf("%w: short stsz",ErrBadMP4)}
			v=uint32(be32(b.buf,at))
		}
		if v==0{return nil,fmt.Errorf("%w: zero-sized sample",ErrBadMP4)}
		out[i]=v
	}
	return out,nil
}
func parseSTTS(b *box,n int)([]uint32,error){
	if b==nil||b.bodyCount()<8{return nil,fmt.Errorf("%w: bad stts",ErrBadMP4)}
	count:=be32(b.buf,b.bodyAt+4)
	if count<1||count>maxFMP4Samples||int64(b.bodyAt+8)+count*8>int64(b.end){return nil,fmt.Errorf("%w: invalid stts entries",ErrBadMP4)}
	out:=make([]uint32,0,n)
	for k:=int64(0);k<count;k++{
		at:=b.bodyAt+8+int(k*8)
		num:=be32(b.buf,at);delta:=uint32(be32(b.buf,at+4))
		if num<0||num>int64(n-len(out))||delta==0{return nil,fmt.Errorf("%w: invalid stts run",ErrBadMP4)}
		for j:=int64(0);j<num;j++{out=append(out,delta)}
	}
	if len(out)!=n{return nil,fmt.Errorf("%w: stts contains %d of %d samples",ErrBadMP4,len(out),n)}
	return out,nil
}
func parseCTTS(b *box,n int)([]int32,error){
	out:=make([]int32,n)
	if b==nil{return out,nil}
	if b.bodyCount()<8{return nil,fmt.Errorf("%w: bad ctts",ErrBadMP4)}
	version:=b.buf[b.bodyAt]
	count:=be32(b.buf,b.bodyAt+4)
	if count<0||count>maxFMP4Samples||int64(b.bodyAt+8)+count*8>int64(b.end){return nil,fmt.Errorf("%w: invalid ctts entries",ErrBadMP4)}
	atSample:=0
	for k:=int64(0);k<count;k++{
		at:=b.bodyAt+8+int(k*8)
		num:=int(be32(b.buf,at));raw:=uint32(be32(b.buf,at+4))
		if num<0||num>n-atSample{return nil,fmt.Errorf("%w: invalid ctts run",ErrBadMP4)}
		value:=int32(raw);if version==0&&raw>math.MaxInt32{return nil,fmt.Errorf("%w: unsigned ctts offset exceeds supported range",ErrBadMP4)}
		for j:=0;j<num;j++{out[atSample]=value;atSample++}
	}
	if atSample!=n{return nil,fmt.Errorf("%w: ctts sample count mismatch",ErrBadMP4)}
	return out,nil
}
func parseChunkOffsets(b *box)([]int64,error){
	if b==nil||b.bodyCount()<8{return nil,fmt.Errorf("%w: bad chunk offsets",ErrBadMP4)}
	count:=be32(b.buf,b.bodyAt+4)
	width:=4;if b.typ=="co64"{width=8}
	if count<1||count>maxFMP4Samples||int64(b.bodyAt+8)+count*int64(width)>int64(b.end){return nil,fmt.Errorf("%w: invalid chunk offsets",ErrBadMP4)}
	out:=make([]int64,int(count))
	for i:=range out{
		at:=b.bodyAt+8+i*width
		if width==4{out[i]=be32(b.buf,at)}else{v:=binary.BigEndian.Uint64(b.buf[at:at+8]);if v>math.MaxInt64{return nil,fmt.Errorf("%w: co64 overflow",ErrBadMP4)};out[i]=int64(v)}
	}
	return out,nil
}
type fmp4ChunkMap struct{firstChunk uint32;samplesPerChunk uint32}
func parseSTSC(b *box)([]fmp4ChunkMap,error){
	if b==nil||b.bodyCount()<8{return nil,fmt.Errorf("%w: bad stsc",ErrBadMP4)}
	count:=be32(b.buf,b.bodyAt+4)
	if count<1||count>maxFMP4Samples||int64(b.bodyAt+8)+count*12>int64(b.end){return nil,fmt.Errorf("%w: invalid stsc",ErrBadMP4)}
	out:=make([]fmp4ChunkMap,0,int(count))
	var last uint32
	for i:=int64(0);i<count;i++{
		at:=b.bodyAt+8+int(i*12)
		first:=uint32(be32(b.buf,at));per:=uint32(be32(b.buf,at+4))
		if first==0||per==0||first<=last{return nil,fmt.Errorf("%w: invalid stsc ordering",ErrBadMP4)}
		out=append(out,fmp4ChunkMap{firstChunk:first,samplesPerChunk:per});last=first
	}
	if out[0].firstChunk!=1{return nil,fmt.Errorf("%w: stsc must start at chunk 1",ErrBadMP4)}
	return out,nil
}
func mapSampleOffsets(sizes []uint32,maps []fmp4ChunkMap,chunks []int64)([]int64,error){
	out:=make([]int64,0,len(sizes));mapIndex:=0
	for chunkIndex,chunkOffset:=range chunks{
		chunkNumber:=uint32(chunkIndex+1)
		for mapIndex+1<len(maps)&&maps[mapIndex+1].firstChunk<=chunkNumber{mapIndex++}
		if maps[mapIndex].firstChunk>chunkNumber{return nil,fmt.Errorf("%w: no stsc entry for chunk",ErrBadMP4)}
		offset:=chunkOffset
		for s:=uint32(0);s<maps[mapIndex].samplesPerChunk&&len(out)<len(sizes);s++{
			size:=sizes[len(out)]
			if offset<0||int64(size)>math.MaxInt64-offset{return nil,fmt.Errorf("%w: sample offset overflow",ErrBadMP4)}
			out=append(out,offset);offset+=int64(size)
		}
	}
	if len(out)!=len(sizes){return nil,fmt.Errorf("%w: chunk map places %d of %d samples",ErrBadMP4,len(out),len(sizes))}
	return out,nil
}
func parseSTSS(b *box,n int)([]bool,bool,error){
	out:=make([]bool,n)
	if b==nil{for i:=range out{out[i]=true};return out,false,nil}
	if b.bodyCount()<8{return nil,false,fmt.Errorf("%w: bad stss",ErrBadMP4)}
	count:=be32(b.buf,b.bodyAt+4)
	if count<1||count>int64(n)||int64(b.bodyAt+8)+count*4>int64(b.end){return nil,true,fmt.Errorf("%w: invalid stss",ErrBadMP4)}
	for i:=int64(0);i<count;i++{
		sampleNumber:=be32(b.buf,b.bodyAt+8+int(i*4))
		if sampleNumber<1||sampleNumber>int64(n){return nil,true,fmt.Errorf("%w: stss sample out of range",ErrBadMP4)}
		out[sampleNumber-1]=true
	}
	return out,true,nil
}

func parseRollGroups(stbl *box,n int)([]uint32,map[uint32]int16){
	indexes:=make([]uint32,n);distances:=make(map[uint32]int16)
	for _,b:=range stbl.children(0){
		if b.typ!="sgpd"||b.bodyCount()<12||fourCC(b.buf[b.bodyAt+4:b.bodyAt+8])!="roll"{continue}
		version:=b.buf[b.bodyAt]
		countAt:=b.bodyAt+8;entriesAt:=b.bodyAt+12;defaultLen:=uint32(2)
		if version>=1{
			defaultLen=uint32(be32(b.buf,b.bodyAt+8));countAt=b.bodyAt+12;entriesAt=b.bodyAt+16
		}
		if version>=2{entriesAt=b.bodyAt+20}
		if countAt+4>b.end{continue}
		count:=be32(b.buf,countAt);if count<0||count>maxFMP4Samples{continue}
		at:=entriesAt
		for idx:=uint32(1);idx<=uint32(count);idx++{
			length:=defaultLen
			if version>=1&&defaultLen==0{
				if at+4>b.end{break};length=uint32(be32(b.buf,at));at+=4
			}
			if length<2||uint64(at)+uint64(length)>uint64(b.end){break}
			distances[idx]=int16(binary.BigEndian.Uint16(b.buf[at:at+2]));at+=int(length)
		}
	}
	for _,b:=range stbl.children(0){
		if b.typ!="sbgp"||b.bodyCount()<12||fourCC(b.buf[b.bodyAt+4:b.bodyAt+8])!="roll"{continue}
		version:=b.buf[b.bodyAt];countAt:=b.bodyAt+8;entriesAt:=b.bodyAt+12
		if version>=1{countAt=b.bodyAt+12;entriesAt=b.bodyAt+16}
		if countAt+4>b.end{continue}
		count:=be32(b.buf,countAt);if count<0||count>maxFMP4Samples||int64(entriesAt)+count*8>int64(b.end){continue}
		sampleIndex:=0
		for k:=int64(0);k<count;k++{
			at:=entriesAt+int(k*8);num:=int(be32(b.buf,at));group:=uint32(be32(b.buf,at+4))
			if num<0{break}
			for j:=0;j<num&&sampleIndex<n;j++{indexes[sampleIndex]=group;sampleIndex++}
		}
	}
	return indexes,distances
}

func pickFMP4Tracks(tracks []*fmp4Track)(*fmp4Track,*fmp4Track){
	var video,audio *fmp4Track
	for _,t:=range tracks{
		if t.kind=="vide"&&video==nil{video=t}
		if t.kind=="soun"&&audio==nil{audio=t}
	}
	return video,audio
}
func buildFMP4Info(tracks []*fmp4Track) FMP4Info {
	out := FMP4Info{Tracks: make([]FMP4TrackInfo, 0, len(tracks))}
	var video, audio *fmp4Track
	for _, t := range tracks {
		var dts uint64
		for _, sample := range t.samples {
			dts += uint64(sample.duration)
		}
		effectiveTicks := int64(dts) - t.editOffset
		if effectiveTicks < 0 {
			effectiveTicks = 0
		}
		duration := float64(effectiveTicks) / float64(t.timescale)
		info := FMP4TrackInfo{
			TrackID: t.id, Kind: t.kind, Codec: t.codec, Timescale: t.timescale,
			DurationSeconds: duration, SampleCount: len(t.samples),
		}
		if t.kind == "vide" {
			info.GOPCount = len(t.gopStarts)
			if video == nil { video = t }
		}
		if t.kind == "soun" && audio == nil { audio = t }
		out.Tracks = append(out.Tracks, info)
		if duration > out.DurationSeconds { out.DurationSeconds = duration }
	}
	if video != nil {
		out.VideoCodec = video.codec
		out.VideoTrackID = video.id
		out.VideoTimescale = video.timescale
		out.GOPCount = len(video.gopStarts)
		out.GOPs = make([]FMP4GOPInfo, 0, len(video.gopStarts))
		for index, sampleStart := range video.gopStarts {
			sampleEnd := len(video.samples)
			if index+1 < len(video.gopStarts) {
				sampleEnd = video.gopStarts[index+1]
			}
			startTicks, endTicks := gopPresentationWindow(video.samples, sampleStart, sampleEnd)
			startTicks = applyFMP4EditOffset(startTicks, video.editOffset)
			endTicks = applyFMP4EditOffset(endTicks, video.editOffset)
			if endTicks < startTicks {
				endTicks = startTicks
			}
			startSec := float64(startTicks) / float64(video.timescale)
			endSec := float64(endTicks) / float64(video.timescale)
			if index > 0 && startSec < out.GOPs[index-1].StartSec {
				startSec = out.GOPs[index-1].StartSec
			}
			if endSec < startSec {
				endSec = startSec
			}
			out.GOPs = append(out.GOPs, FMP4GOPInfo{
				Index: index,
				StartSec: startSec,
				EndSec: endSec,
			})
		}
	}
	if audio != nil {
		out.AudioCodec = audio.codec
		out.AudioTrackID = audio.id
		out.AudioTimescale = audio.timescale
		out.AudioEditOffsetSeconds = float64(audio.editOffset) / float64(audio.timescale)
		if len(audio.samples) > 0 {
			out.AudioRollDistance = int(audio.rollDistances[audio.samples[0].groupIndex])
		}
	}
	return out
}

func sampleEntryChildOffset(entry *box) int {
	if entry==nil{return 0}
	switch entry.typ {
	case "encv","hvc1","hev1","avc1","avc3":
		return 78
	case "enca","mp4a":
		offset:=28
		if entry.bodyCount()>=10 {
			version:=be16(entry.buf,entry.bodyAt+8)
			if version==1{offset+=16}else if version==2{offset+=36}
		}
		return offset
	default:
		return 0
	}
}

func fmp4CodecString(entry *box) (string, error) {
	kind := entry.typ
	childStart := sampleEntryChildOffset(entry)
	if kind == "encv" || kind == "enca" {
		sinf := findEntryChild(entry, childStart, "sinf")
		if sinf == nil {
			return "", fmt.Errorf("%w: protected sample entry lacks sinf", ErrBadMP4)
		}
		frma := sinf.find("frma")
		if frma == nil || frma.bodyCount() < 4 {
			return "", fmt.Errorf("%w: protected sample entry lacks frma", ErrBadMP4)
		}
		kind = fourCC(frma.buf[frma.bodyAt : frma.bodyAt+4])
	}
	switch kind {
	case "hvc1", "hev1":
		hvcc := findEntryChild(entry, 78, "hvcC")
		if hvcc == nil || hvcc.bodyCount() < 23 {
			return "", fmt.Errorf("%w: HEVC sample entry lacks valid hvcC", ErrBadMP4)
		}
		b := hvcc.buf[hvcc.bodyAt:hvcc.end]
		profileByte := b[1]
		profile := int(profileByte & 0x1f)
		space := profileByte >> 6
		profileName := fmt.Sprintf("%d", profile)
		if space > 0 && space <= 3 {
			profileName = string(rune('A'+space-1)) + profileName
		}
		compat := fmt.Sprintf("%X", bits.Reverse32(binary.BigEndian.Uint32(b[2:6])))
		tier := "L"
		if profileByte&0x20 != 0 {
			tier = "H"
		}
		codec := fmt.Sprintf("%s.%s.%s.%s%d", kind, profileName, compat, tier, b[12])
		lastConstraint := 11
		for lastConstraint >= 6 && b[lastConstraint] == 0 {
			lastConstraint--
		}
		if lastConstraint >= 6 {
			parts := make([]string, 0, lastConstraint-5)
			for i := 6; i <= lastConstraint; i++ {
				parts = append(parts, fmt.Sprintf("%02X", b[i]))
			}
			codec += "." + strings.Join(parts, ".")
		}
		return codec, nil
	case "avc1", "avc3":
		avcc := findEntryChild(entry, 78, "avcC")
		if avcc == nil || avcc.bodyCount() < 4 {
			return "", fmt.Errorf("%w: AVC sample entry lacks avcC", ErrBadMP4)
		}
		b := avcc.buf[avcc.bodyAt:avcc.end]
		return fmt.Sprintf("%s.%02X%02X%02X", kind, b[1], b[2], b[3]), nil
	case "mp4a":
		if esds := findEntryChild(entry, childStart, "esds"); esds != nil {
			if objectType := parseFMP4AACObjectType(esds); objectType > 0 {
				return fmt.Sprintf("mp4a.40.%d", objectType), nil
			}
		}
		return "mp4a.40.2", nil
	default:
		return kind, nil
	}
}

func parseFMP4Descriptor(data []byte, offset, end int) (tag, bodyStart, bodyEnd, next int, ok bool) {
	if offset < 0 || end > len(data) || offset >= end {
		return 0, 0, 0, 0, false
	}
	tag = int(data[offset])
	p := offset + 1
	length := 0
	foundLength := false
	for i := 0; i < 4; i++ {
		if p >= end {
			return 0, 0, 0, 0, false
		}
		value := data[p]
		p++
		length = (length << 7) | int(value&0x7f)
		if value&0x80 == 0 {
			foundLength = true
			break
		}
	}
	if !foundLength || length < 0 || length > end-p {
		return 0, 0, 0, 0, false
	}
	return tag, p, p + length, p + length, true
}

func parseFMP4AudioObjectType(config []byte) int {
	if len(config) == 0 {
		return 0
	}
	objectType := int(config[0] >> 3)
	if objectType == 31 {
		if len(config) < 2 {
			return 0
		}
		objectType = 32 + ((int(config[0]) & 0x07) << 3) + int(config[1]>>5)
	}
	if objectType <= 0 || objectType > 63 {
		return 0
	}
	return objectType
}

func parseFMP4AACObjectType(esds *box) int {
	if esds == nil || esds.bodyCount() < 4 {
		return 0
	}
	data := esds.buf
	tag, esStart, esEnd, _, ok := parseFMP4Descriptor(data, esds.bodyAt+4, esds.end)
	if !ok || tag != 3 || esEnd-esStart < 3 {
		return 0
	}
	flags := data[esStart+2]
	p := esStart + 3
	if flags&0x80 != 0 {
		p += 2
	}
	if flags&0x40 != 0 {
		if p >= esEnd {
			return 0
		}
		p += 1 + int(data[p])
	}
	if flags&0x20 != 0 {
		p += 2
	}
	if p > esEnd {
		return 0
	}
	for p < esEnd {
		descriptorTag, descriptorStart, descriptorEnd, next, valid := parseFMP4Descriptor(data, p, esEnd)
		if !valid {
			return 0
		}
		if descriptorTag == 4 {
			if descriptorEnd-descriptorStart < 13 {
				return 0
			}
			child := descriptorStart + 13
			for child < descriptorEnd {
				childTag, childStart, childEnd, childNext, childOK := parseFMP4Descriptor(data, child, descriptorEnd)
				if !childOK {
					return 0
				}
				if childTag == 5 {
					return parseFMP4AudioObjectType(data[childStart:childEnd])
				}
				child = childNext
			}
		}
		p = next
	}
	return 0
}

func findEntryChild(entry *box, childStart int, kind string) *box {
	for _, child := range entry.children(childStart) {
		if child.typ == kind {
			return child
		}
	}
	return nil
}

func zeroFullBoxDuration(raw []byte, version0Offset, version1Offset int) []byte {
	out := append([]byte(nil), raw...)
	b, ok := parseBox(out, 0, len(out))
	if !ok || b.bodyCount() < 4 { return out }
	if out[b.bodyAt] == 1 {
		at := b.bodyAt+version1Offset
		if at >= b.bodyAt && at+8 <= b.end { for i:=at; i<at+8; i++ { out[i]=0 } }
	} else {
		at := b.bodyAt+version0Offset
		if at >= b.bodyAt && at+4 <= b.end { for i:=at; i<at+4; i++ { out[i]=0 } }
	}
	return out
}

func zeroElstSegmentDuration(raw []byte) []byte {
	out := append([]byte(nil), raw...)
	edts, ok := parseBox(out, 0, len(out))
	if !ok { return out }
	elst := edts.find("elst")
	if elst == nil || elst.bodyCount() < 8 { return out }
	version := elst.buf[elst.bodyAt]
	count := be32(elst.buf, elst.bodyAt+4)
	entrySize := 12
	if version == 1 { entrySize=20 } else if version != 0 { return out }
	if count < 1 || count > 1024 || int64(elst.bodyAt+8)+count*int64(entrySize)>int64(elst.end) { return out }
	for i:=int64(0); i<count; i++ {
		at := elst.bodyAt+8+int(i)*entrySize
		var mediaTime int64
		if version==1 { mediaTime=int64(binary.BigEndian.Uint64(out[at+8:at+16])) } else { mediaTime=int64(int32(binary.BigEndian.Uint32(out[at+4:at+8]))) }
		if mediaTime < 0 { continue }
		width:=4; if version==1 { width=8 }
		for j:=at; j<at+width; j++ { out[j]=0 }
	}
	return out
}

func buildFMP4Init(moov []byte, track *fmp4Track) ([]byte, error) {
	root, ok := parseBox(moov,0,len(moov))
	if !ok || root.typ!="moov" { return nil,fmt.Errorf("%w: invalid moov for init segment",ErrBadMP4) }
	children:=make([][]byte,0); found:=false
	for _,child:=range root.children(0) {
		switch child.typ {
		case "trak":
			if child.at==track.trakAt {
				raw,err:=rebuildFMP4Track(child); if err!=nil{return nil,err}
				children=append(children,raw); found=true
			}
		case "mvhd":
			children=append(children,zeroFullBoxDuration(child.buf[child.at:child.end],16,24))
		case "mvex","pssh":
			// Rebuild mvex for one track and omit global CENC signaling.
		default:
			children=append(children,append([]byte(nil),child.buf[child.at:child.end]...))
		}
	}
	if !found{return nil,fmt.Errorf("%w: track disappeared from moov",ErrBadMP4)}
	trexBody:=append(fmp4U32(track.id),fmp4U32(1)...)
	trexBody=append(trexBody,fmp4U32(0)...);trexBody=append(trexBody,fmp4U32(0)...);trexBody=append(trexBody,fmp4U32(0)...)
	trex:=makeFMP4FullBox("trex",0,0,trexBody)
	children=append(children,makeFMP4Box("mvex",trex))
	ftyp:=makeFMP4Box("ftyp",append(append([]byte("iso6"),fmp4U32(1)...),append([]byte("iso6"),[]byte("mp41dash")...)...))
	return append(ftyp,makeFMP4Box("moov",joinFMP4(children))...),nil
}

func rebuildFMP4Track(trak *box) ([]byte, error) {
	children:=make([][]byte,0)
	for _,child:=range trak.children(0) {
		switch child.typ {
		case "tkhd":
			children=append(children,zeroFullBoxDuration(child.buf[child.at:child.end],20,28))
		case "edts":
			children=append(children,zeroElstSegmentDuration(child.buf[child.at:child.end]))
		case "mdia":
			mdiaChildren:=make([][]byte,0)
			for _,mc:=range child.children(0) {
				switch mc.typ {
				case "mdhd":
					mdiaChildren=append(mdiaChildren,zeroFullBoxDuration(mc.buf[mc.at:mc.end],16,24))
				case "minf":
					minfChildren:=make([][]byte,0)
					for _,mic:=range mc.children(0) {
						if mic.typ=="stbl" {
							raw,err:=rebuildFMP4Stbl(mic);if err!=nil{return nil,err}
							minfChildren=append(minfChildren,raw)
						}else{minfChildren=append(minfChildren,append([]byte(nil),mic.buf[mic.at:mic.end]...))}
					}
					minfRaw:=copyMP4Header(mc,makeFMP4Box("minf",joinFMP4(minfChildren)))
					mdiaChildren=append(mdiaChildren,minfRaw)
				default:
					mdiaChildren=append(mdiaChildren,append([]byte(nil),mc.buf[mc.at:mc.end]...))
				}
			}
			mdiaRaw:=copyMP4Header(child,makeFMP4Box("mdia",joinFMP4(mdiaChildren)))
			children=append(children,mdiaRaw)
		default:
			children=append(children,append([]byte(nil),child.buf[child.at:child.end]...))
		}
	}
	return copyMP4Header(trak,makeFMP4Box("trak",joinFMP4(children))),nil
}

func rebuildFMP4Stbl(stbl *box)([]byte,error){
	children:=make([][]byte,0)
	for _,child:=range stbl.children(0){
		switch child.typ{
		case "stts","stsc","stsz","stco","co64","ctts","stss":
			children=append(children,emptyFMP4Table(child.typ))
		case "stsd":
			raw,err:=rebuildFMP4Stsd(child);if err!=nil{return nil,err};children=append(children,raw)
		case "sbgp","senc","saiz","saio","free","sinf","pssh":
			// Source-to-sample groups and CENC auxiliary/protection boxes are
			// rebuilt or omitted from the clear init segment.
		case "sgpd":
			if child.bodyCount() >= 8 && fourCC(child.buf[child.bodyAt+4:child.bodyAt+8]) == "seig" { continue }
			children = append(children, append([]byte(nil), child.buf[child.at:child.end]...))
		default:
			children=append(children,append([]byte(nil),child.buf[child.at:child.end]...))
		}
	}
	out:=makeFMP4Box("stbl",joinFMP4(children));return copyMP4Header(stbl,out),nil
}
func rebuildFMP4Stsd(stsd *box) ([]byte,error) {
	if stsd==nil||stsd.bodyCount()<8{return nil,fmt.Errorf("%w: invalid stsd",ErrBadMP4)}
	body:=append([]byte(nil),stsd.buf[stsd.bodyAt:stsd.bodyAt+8]...)
	entries:=stsd.children(8)
	count:=binary.BigEndian.Uint32(body[4:8])
	if int(count)!=len(entries){return nil,fmt.Errorf("%w: stsd entry count mismatch",ErrBadMP4)}
	for _,entry:=range entries{
		clearEntry,err:=rebuildFMP4SampleEntry(entry);if err!=nil{return nil,err}
		body=append(body,clearEntry...)
	}
	out:=makeFMP4Box("stsd",body);return copyMP4Header(stsd,out),nil
}

func rebuildFMP4SampleEntry(entry *box)([]byte,error){
	if entry==nil{return nil,fmt.Errorf("%w: missing sample entry",ErrBadMP4)}
	kind:=entry.typ
	childStart:=sampleEntryChildOffset(entry)
	if kind=="encv"||kind=="enca" {
		sinf:=findEntryChild(entry,childStart,"sinf")
		if sinf==nil{return nil,fmt.Errorf("%w: protected sample entry lacks sinf",ErrBadMP4)}
		frma:=sinf.find("frma")
		if frma==nil||frma.bodyCount()<4{return nil,fmt.Errorf("%w: protected sample entry lacks frma",ErrBadMP4)}
		kind=fourCC(frma.buf[frma.bodyAt:frma.bodyAt+4])
		childStart=sampleEntryChildOffset(entry)
	}
	if entry.bodyCount()<childStart{return nil,fmt.Errorf("%w: short fixed sample-entry header",ErrBadMP4)}
	children:=make([][]byte,0)
	for _,child:=range entry.children(childStart){
		if child.typ=="sinf"||child.typ=="free"||child.typ=="senc"||child.typ=="saiz"||child.typ=="saio"||child.typ=="pssh"{continue}
		children=append(children,append([]byte(nil),child.buf[child.at:child.end]...))
	}
	body:=append([]byte(nil),entry.buf[entry.bodyAt:entry.bodyAt+childStart]...)
	body=append(body,joinFMP4(children)...)
	out:=makeFMP4Box(kind,body)
	headerSize:=entry.bodyAt-entry.at
	if headerSize==16 {
		large:=make([]byte,16+len(out)-8)
		binary.BigEndian.PutUint32(large[:4],1)
		copy(large[4:8],out[4:8])
		binary.BigEndian.PutUint64(large[8:16],uint64(len(large)))
		copy(large[16:],out[8:])
		return large,nil
	}
	binary.BigEndian.PutUint32(out[:4],uint32(len(out)))
	return out,nil
}

func emptyFMP4Table(typ string)[]byte{
	switch typ{
	case "stsz":return makeFMP4FullBox("stsz",0,0,make([]byte,8))
	case "stco","co64","stts","stsc","ctts","stss":return makeFMP4FullBox(typ,0,0,make([]byte,4))
	default:return makeFMP4Box(typ,nil)
	}
}
func makeFMP4Box(typ string,body []byte)[]byte{
	out:=make([]byte,8+len(body));binary.BigEndian.PutUint32(out[:4],uint32(len(out)));copy(out[4:8],typ);copy(out[8:],body);return out
}
func makeFMP4FullBox(typ string,version byte,flags uint32,body []byte)[]byte{
	payload:=make([]byte,4+len(body));payload[0]=version;payload[1]=byte(flags>>16);payload[2]=byte(flags>>8);payload[3]=byte(flags);copy(payload[4:],body);return makeFMP4Box(typ,payload)
}
func copyMP4Header(original *box,rebuilt []byte)[]byte{
	headerSize:=original.bodyAt-original.at
	if len(rebuilt)<8||headerSize<8{return rebuilt}
	if headerSize==16{
		out:=make([]byte,16+len(rebuilt)-8);copy(out[:8],rebuilt[:8]);binary.BigEndian.PutUint32(out[:4],1);binary.BigEndian.PutUint64(out[8:16],uint64(len(out)));copy(out[16:],rebuilt[8:]);copy(out[4:8],original.buf[original.at+4:original.at+8]);return out
	}
	binary.BigEndian.PutUint32(rebuilt[:4],uint32(len(rebuilt)));copy(rebuilt[4:8],original.buf[original.at+4:original.at+8]);return rebuilt
}
func fmp4U32(value uint32)[]byte{out:=make([]byte,4);binary.BigEndian.PutUint32(out,value);return out}
func fmp4U64(value uint64)[]byte{out:=make([]byte,8);binary.BigEndian.PutUint64(out,value);return out}
func fmp4I32(value int32)[]byte{out:=make([]byte,4);binary.BigEndian.PutUint32(out,uint32(value));return out}
func joinFMP4(parts [][]byte)[]byte{var out []byte;for _,part:=range parts{out=append(out,part...)};return out}

func buildFMP4TrackFragment(track *fmp4Track, indices []int, payloads map[fmp4SampleRef][]byte, sequence uint32) ([]byte, error) {
	if len(indices)==0{return nil,fmt.Errorf("%w: empty media segment",ErrBadMP4)}
	first:=track.samples[indices[0]]
	if track.kind=="vide"&&!first.sync{return nil,fmt.Errorf("%w: media segment does not start at a random access sample",ErrBadMP4)}
	var media []byte
	for _,i:=range indices{
		if i<0||i>=len(track.samples){return nil,fmt.Errorf("%w: media sample index out of range",ErrBadMP4)}
		s:=track.samples[i];data:=payloads[fmp4SampleRef{track:track,index:i}]
		if len(data)!=int(s.size){return nil,fmt.Errorf("%w: clear sample bytes not fetched",ErrBadMP4)}
		media=append(media,data...)
	}
	mfhd:=makeFMP4FullBox("mfhd",0,0,fmp4U32(sequence))
	tfhd:=makeFMP4FullBox("tfhd",0,0x020000,fmp4U32(track.id))
	tfdt:=makeFMP4FullBox("tfdt",1,0,fmp4U64(first.decodeTime))
	trunBody:=append(fmp4U32(uint32(len(indices))),fmp4I32(0)...)
	for _,i:=range indices{
		s:=track.samples[i]
		trunBody=append(trunBody,fmp4U32(s.duration)...);trunBody=append(trunBody,fmp4U32(s.size)...)
		flags:=uint32(0x02000000);if track.kind=="vide"&&!s.sync{flags=0x01010000}
		trunBody=append(trunBody,fmp4U32(flags)...);trunBody=append(trunBody,fmp4I32(s.composition)...)
	}
	trun:=makeFMP4FullBox("trun",1,0x000f01,trunBody)
	trafChildren:=[][]byte{tfhd,tfdt,trun}
	if track.kind=="soun"{if sbgp:=buildRollSampleGroup(track,indices);len(sbgp)>0{trafChildren=append(trafChildren,sbgp)}}
	traf:=makeFMP4Box("traf",joinFMP4(trafChildren))
	moof:=makeFMP4Box("moof",append(mfhd,traf...))
	dataOffset:=int32(len(moof)+8)
	binary.BigEndian.PutUint32(trunBody[4:8],uint32(dataOffset))
	trun=makeFMP4FullBox("trun",1,0x000f01,trunBody)
	trafChildren[2]=trun
	traf=makeFMP4Box("traf",joinFMP4(trafChildren))
	moof=makeFMP4Box("moof",append(mfhd,traf...))
	mdat:=makeFMP4Box("mdat",media)
	return append(moof,mdat...),nil
}

func buildRollSampleGroup(track *fmp4Track, indices []int) []byte {
  if track == nil || len(indices) == 0 { return nil }
  type run struct { count uint32; index uint32 }
  runs := make([]run, 0)
  for _, sampleIndex := range indices {
    if sampleIndex < 0 || sampleIndex >= len(track.samples) { return nil }
    group := track.samples[sampleIndex].groupIndex
    if len(runs) > 0 && runs[len(runs)-1].index == group { runs[len(runs)-1].count++; continue }
    runs = append(runs, run{count:1,index:group})
  }
  hasRoll := false
  for _, r := range runs { if r.index != 0 { hasRoll = true; break } }
  if !hasRoll { return nil }
  body := append([]byte("roll"), fmp4U32(uint32(len(runs)))...)
  for _, r := range runs { body = append(body, fmp4U32(r.count)...); body = append(body, fmp4U32(r.index)...) }
  return makeFMP4FullBox("sbgp", 0, 0, body)
}

func fmp4Signed16(value []byte)int16{return int16(binary.BigEndian.Uint16(value))}

func normalizeHEVCLevels(moov []byte) bool {
	root,ok:=parseBox(moov,0,len(moov));if !ok||root.typ!="moov"{return false}
	changed:=false
	for _,trak:=range root.children(0){
		if trak.typ!="trak"{continue}
		stsd:=trak.find("mdia","minf","stbl","stsd");if stsd==nil||stsd.bodyCount()<8{continue}
		for _,entry:=range stsd.children(8){
			if entry.typ!="hvc1"&&entry.typ!="hev1"&&entry.typ!="encv"{continue}
			if entry.bodyCount()<78{continue}
			width:=uint64(be16(entry.buf,entry.bodyAt+24));height:=uint64(be16(entry.buf,entry.bodyAt+26))
			if width==0||height==0{continue}
			hvcc:=findEntryChild(entry,78,"hvcC");if hvcc==nil||hvcc.bodyCount()<23{continue}
			body:=hvcc.buf[hvcc.bodyAt:hvcc.end]
			requiredDPB:=requiredHEVCDPB(body)
			target:=hevcLevelIDFor(width,height,requiredDPB)
			if body[12]<=target{continue}
			body[12]=target;changed=true
			if patchHEVCParameterSets(body,target){changed=true}
		}
	}
	return changed
}
func hevcLevelIDFor(width,height,requiredDPB uint64)byte{
	levels:=[]struct{id byte;maxPs,maxLumaSR uint64}{
		{30,36864,552960},{60,122880,3686400},{63,245760,7372800},{90,552960,16588800},
		{93,983040,33177600},{120,2228224,66846720},{123,2228224,133693440},{150,8912896,267386880},
		{153,8912896,534773760},{156,8912896,1069547520},{180,35651584,1069547520},
		{183,35651584,2139095040},{186,35651584,4278190080},
	}
	if requiredDPB==0{requiredDPB=8}
	luma:=width*height
	if luma==0||width>math.MaxUint64/height{return 186}
	rate:=luma*60
	for _,l:=range levels{if luma<=l.maxPs&&rate<=l.maxLumaSR&&hevcMaxDPBSize(l.maxPs,luma)>=requiredDPB{return l.id}}
	return 186
}
func hevcMaxDPBSize(maxLumaPS,luma uint64)uint64{
	if maxLumaPS==0{return 0}
	switch{
	case luma<=maxLumaPS/4:return 16
	case luma<=maxLumaPS/2:return 12
	case luma<=(3*maxLumaPS)/4:return 8
	default:return 6
	}
}
func requiredHEVCDPB(hvcc []byte)uint64{
	const fallback uint64=8
	if len(hvcc)<23{return fallback}
	count:=int(hvcc[22]);at:=23
	for i:=0;i<count;i++{
		if at+3>len(hvcc){return fallback}
		typ:=hvcc[at]&0x3f;nals:=int(binary.BigEndian.Uint16(hvcc[at+1:at+3]));at+=3
		for j:=0;j<nals;j++{
			if at+2>len(hvcc){return fallback};n:=int(binary.BigEndian.Uint16(hvcc[at:at+2]));at+=2
			if at+n>len(hvcc){return fallback}
			if typ==32{if v,ok:=parseHEVCVPSMaxDPB(hvcc[at:at+n]);ok{return v}}
			at+=n
		}
	}
	return fallback
}
type fmp4BitReader struct{data []byte;pos int}
func(r *fmp4BitReader)readBit()(uint8,bool){if r.pos<0||r.pos>=len(r.data)*8{return 0,false};b:=(r.data[r.pos/8]>>(7-uint(r.pos&7)))&1;r.pos++;return b,true}
func(r *fmp4BitReader)readBits(n int)(uint32,bool){if n<0||n>32{return 0,false};var v uint32;for i:=0;i<n;i++{b,ok:=r.readBit();if !ok{return 0,false};v=(v<<1)|uint32(b)};return v,true}
func(r *fmp4BitReader)skip(n int)bool{if n<0||r.pos>len(r.data)*8-n{return false};r.pos+=n;return true}
func(r *fmp4BitReader)readUE()(uint64,bool){zeros:=0;for{b,ok:=r.readBit();if !ok{return 0,false};if b!=0{break};zeros++;if zeros>31{return 0,false}};if zeros==0{return 0,true};suffix,ok:=r.readBits(zeros);if !ok{return 0,false};return (uint64(1)<<uint(zeros))-1+uint64(suffix),true}
func parseHEVCVPSMaxDPB(nal []byte)(uint64,bool){
	if len(nal)<=2{return 0,false};rbsp:=make([]byte,0,len(nal)-2);zeros:=0
	for _,b:=range nal[2:]{if zeros==2&&b==3{zeros=0;continue};rbsp=append(rbsp,b);if b==0{zeros++}else{zeros=0}}
	r:=fmp4BitReader{data:rbsp};if !r.skip(12){return 0,false};maxSub,ok:=r.readBits(3);if !ok||maxSub>6{return 0,false};if !r.skip(17+96){return 0,false}
	type flags struct{profile,level bool};var subs [7]flags
	for i:=0;i<int(maxSub);i++{p,ok:=r.readBit();if !ok{return 0,false};l,ok:=r.readBit();if !ok{return 0,false};subs[i]=flags{p!=0,l!=0}}
	if maxSub>0&&!r.skip((8-int(maxSub))*2){return 0,false}
	for _,f:=range subs[:maxSub]{if f.profile&&!r.skip(88){return 0,false};if f.level&&!r.skip(8){return 0,false}}
	present,ok:=r.readBit();if !ok{return 0,false};first:=0;if present==0{first=int(maxSub)};maxDPB:=uint64(1)
	for i:=first;i<=int(maxSub);i++{v,ok:=r.readUE();if !ok{return 0,false};if _,ok=r.readUE();!ok{return 0,false};if _,ok=r.readUE();!ok{return 0,false};if v+1>maxDPB{maxDPB=v+1}}
	if maxDPB>16{maxDPB=16};return maxDPB,true
}
func patchHEVCNALLevel(nal []byte,target int,level byte)bool{
	if len(nal)<=2{return false};rbsp:=0;zeros:=0
	for i:=2;i<len(nal);i++{if zeros==2&&nal[i]==3{zeros=0;continue};if rbsp==target{if nal[i]==level{return false};nal[i]=level;return true};if nal[i]==0{zeros++}else{zeros=0};rbsp++}
	return false
}
func patchHEVCParameterSets(hvcc []byte,level byte)bool{
	if len(hvcc)<23{return false};arrays:=int(hvcc[22]);at:=23;changed:=false
	for i:=0;i<arrays;i++{if at+3>len(hvcc){return changed};target:=-1;switch hvcc[at]&0x3f{case 32:target=15;case 33:target=12};count:=int(binary.BigEndian.Uint16(hvcc[at+1:at+3]));at+=3
		for j:=0;j<count;j++{if at+2>len(hvcc){return changed};n:=int(binary.BigEndian.Uint16(hvcc[at:at+2]));at+=2;if at+n>len(hvcc){return changed};if target>=0&&patchHEVCNALLevel(hvcc[at:at+n],target,level){changed=true};at+=n}
	}
	return changed
}

func parseEditMediaTime(trak *box, timescale int64) int64 {
	_ = timescale
	if trak==nil{return 0}
	edts:=trak.find("edts");if edts==nil{return 0}
	elst:=edts.find("elst");if elst==nil||elst.bodyCount()<8{return 0}
	version:=elst.buf[elst.bodyAt]
	count:=be32(elst.buf,elst.bodyAt+4)
	entrySize:=12
	if version==1{entrySize=20}else if version!=0{return 0}
	if count<1||count>1024||int64(elst.bodyAt+8)+count*int64(entrySize)>int64(elst.end){return 0}
	for i:=int64(0);i<count;i++{
		at:=elst.bodyAt+8+int(i)*entrySize
		var mediaTime int64
		if version==1{mediaTime=int64(binary.BigEndian.Uint64(elst.buf[at+8:at+16]))}else{mediaTime=int64(int32(binary.BigEndian.Uint32(elst.buf[at+4:at+8])))}
		if mediaTime>=0{return mediaTime}
	}
	return 0
}

