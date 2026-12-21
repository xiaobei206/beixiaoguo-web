package cenc

import (
  "bytes"
  "encoding/binary"
  "fmt"
  "math"
  "strings"
  "testing"
	"sync"
)

type fmp4TestFixture struct { layout *Layout; file []byte; video [][]byte; audio [][]byte }

func makeFMP4TestFixture() (fmp4TestFixture, error) {
  video := [][]byte{{0x10,0x11,0x12,0x13},{0x20,0x21,0x22,0x23},{0x30,0x31,0x32,0x33},{0x40,0x41,0x42,0x43}}
  audio := [][]byte{{0xa0,0xa1},{0xb0,0xb1},{0xc0,0xc1},{0xd0,0xd1},{0xe0,0xe1},{0xf0,0xf1},{0x70,0x71}}
  ftyp := makeBox("ftyp", append(append([]byte("iso6"), u32(1)...), []byte("iso6mp41dash")...))
  zerosV := make([]int64,len(video)); zerosA := make([]int64,len(audio))
  makeMovie := func(vo, ao []int64) []byte {
    mvhdBody := make([]byte,96)
    binary.BigEndian.PutUint32(mvhdBody[8:12],1000)
    binary.BigEndian.PutUint32(mvhdBody[12:16],400)
    binary.BigEndian.PutUint32(mvhdBody[92:96],3)
    mvhd := fullBox("mvhd",mvhdBody)
    editMediaTime:=int32(2048)
    videoTrack:=makeFMP4TestTrack(1,"vide",90000,video,vo,makeHEVCTestSampleEntry(),3000,[]int32{-100,100,-100,100},[]uint32{1,3},nil)
    audioTrack:=makeFMP4TestTrack(2,"soun",44100,audio,ao,makeAudioTestSampleEntry(44100),1024,nil,nil,&editMediaTime)
    return makeBox("moov",concat([][]byte{mvhd,videoTrack,audioTrack}))
  }
  moov0:=makeMovie(zerosV,zerosA)
  var payload []byte
  vo:=make([]int64,len(video)); ao:=make([]int64,len(audio))
  dataStart:=int64(len(ftyp)+len(moov0)+8)
  for i:=0;i<len(video)||i<len(audio);i++ {
    if i<len(video) { vo[i]=dataStart+int64(len(payload)); payload=append(payload,video[i]...) }
    if i<len(audio) { ao[i]=dataStart+int64(len(payload)); payload=append(payload,audio[i]...) }
  }
  moov:=makeMovie(vo,ao)
  if len(moov)!=len(moov0) { return fmp4TestFixture{},fmt.Errorf("moov size changed after chunk offsets: %d -> %d",len(moov0),len(moov)) }
  mdat:=makeBox("mdat",payload)
  file:=append(append(append([]byte(nil),ftyp...),moov...),mdat...)
  layout:=&Layout{moovOffset:int64(len(ftyp)),moov:append([]byte(nil),moov...)}
  return fmp4TestFixture{layout:layout,file:file,video:video,audio:audio},nil
}

func makeFMP4TestTrack(id uint32,handler string,timescale uint32,samples [][]byte,offsets []int64,sampleEntry []byte,delta uint32,composition []int32,syncSamples []uint32,editMediaTime *int32) []byte {
  tkhdBody:=make([]byte,80); binary.BigEndian.PutUint32(tkhdBody[8:12],id); binary.BigEndian.PutUint32(tkhdBody[16:20],uint32(len(samples))*delta)
  if handler=="vide" { binary.BigEndian.PutUint32(tkhdBody[72:76],640<<16); binary.BigEndian.PutUint32(tkhdBody[76:80],360<<16) }
  tkhd:=fullBox("tkhd",tkhdBody)
  mdhdBody:=make([]byte,20); binary.BigEndian.PutUint32(mdhdBody[8:12],timescale); binary.BigEndian.PutUint32(mdhdBody[12:16],uint32(len(samples))*delta)
  mdhd:=fullBox("mdhd",mdhdBody)
  hdlrBody:=append(u32(0),[]byte(handler)...); hdlrBody=append(hdlrBody,make([]byte,12)...); hdlrBody=append(hdlrBody,0)
  hdlr:=fullBox("hdlr",hdlrBody)
  stsd:=fullBox("stsd",append(u32(1),sampleEntry...))
  sttsBody:=append(u32(1),u32(int64(len(samples)))...); sttsBody=append(sttsBody,u32(int64(delta))...); stts:=fullBox("stts",sttsBody)
  tables:=[][]byte{stsd,stts}
  if len(composition)>0 {
    cttsBody:=append(u32(int64(len(composition))),nil...)
    for _,offset:=range composition { cttsBody=append(cttsBody,u32(1)...); cttsBody=append(cttsBody,u32(int64(offset))...) }
    ctts:=fullBox("ctts",cttsBody); ctts[8]=1; tables=append(tables,ctts)
  }
  if len(syncSamples)>0 { body:=append(u32(int64(len(syncSamples))),nil...); for _,sample:=range syncSamples { body=append(body,u32(int64(sample))...) }; tables=append(tables,fullBox("stss",body)) }
  stszBody:=append(u32(0),u32(int64(len(samples)))...); for _,sample:=range samples { stszBody=append(stszBody,u32(int64(len(sample)))...) }; stsz:=fullBox("stsz",stszBody)
  stsc:=fullBox("stsc",concat([][]byte{u32(1),u32(1),u32(1),u32(1)}))
  stcoBody:=append(u32(int64(len(offsets))),nil...); for _,offset:=range offsets { stcoBody=append(stcoBody,u32(offset)...)}; stco:=fullBox("stco",stcoBody)
  tables=append(tables,stsz,stsc,stco)
  if handler=="soun" {
    sgpdBody:=append([]byte("roll"),u32(1)...); sgpdBody=append(sgpdBody,u16(-1)...)
    sbgpBody:=append([]byte("roll"),u32(1)...); sbgpBody=append(sbgpBody,u32(int64(len(samples)))...); sbgpBody=append(sbgpBody,u32(1)...)
    tables=append(tables,fullBox("sgpd",sgpdBody),fullBox("sbgp",sbgpBody))
  }
  stbl:=makeBox("stbl",concat(tables))
  var header []byte
  if handler=="vide" { header=fullBoxFlags("vmhd",1,[]byte{0,0,0,0,0,0,0,0}) } else { header=fullBox("smhd",[]byte{0,0,0,0}) }
  url:=fullBoxFlags("url ",1,nil); dref:=fullBox("dref",append(u32(1),url...)); dinf:=makeBox("dinf",dref)
  minf:=makeBox("minf",concat([][]byte{header,dinf,stbl}))
  mdia:=makeBox("mdia",concat([][]byte{mdhd,hdlr,minf}))
  children:=[][]byte{tkhd}
  if editMediaTime!=nil { elstBody:=concat([][]byte{u32(1),u32(400),u32(int64(*editMediaTime)),[]byte{0,1,0,0}}); children=append(children,makeBox("edts",fullBox("elst",elstBody))) }
  children=append(children,mdia)
  return makeBox("trak",concat(children))
}

func makeHEVCTestSampleEntry() []byte {
  body:=make([]byte,78); binary.BigEndian.PutUint16(body[6:8],1); binary.BigEndian.PutUint16(body[24:26],640); binary.BigEndian.PutUint16(body[26:28],360)
  hvcc:=make([]byte,23); hvcc[0]=1; hvcc[1]=1; binary.BigEndian.PutUint32(hvcc[2:6],0x60000000); hvcc[12]=186; hvcc[22]=0
  sinf:=makeBox("sinf",makeBox("frma",[]byte("hvc1")))
  return makeBox("encv",append(append(body,makeBox("hvcC",hvcc)...),sinf...))
}

func makeAudioTestSampleEntry(timescale uint32) []byte {
  body:=make([]byte,28); binary.BigEndian.PutUint16(body[6:8],1); binary.BigEndian.PutUint16(body[16:18],2); binary.BigEndian.PutUint16(body[18:20],16); binary.BigEndian.PutUint32(body[24:28],timescale<<16)
  esds:=fullBox("esds",[]byte{0x03,0x80,0x80,0x80,0x00})
  sinf:=makeBox("sinf",makeBox("frma",[]byte("mp4a")))
  return makeBox("enca",append(append(body,esds...),sinf...))
}

func fmp4FindTopLevel(data []byte, typ string) *box {
  for at:=0; at<len(data); { b,ok:=parseBox(data,at,len(data)); if !ok { return nil }; if b.typ==typ { return b }; at=b.end }
  return nil
}

func moovBoxEntryHVCC(moov []byte)*box {
  root,ok:=parseBox(moov,0,len(moov)); if !ok{return nil}; stsd:=root.find("trak","mdia","minf","stbl","stsd"); if stsd==nil{return nil}
  for _,entry:=range stsd.children(8) { if entry.typ=="hvc1"||entry.typ=="encv" { return findEntryChild(entry,78,"hvcC") } }; return nil
}

func TestFMP4MetadataAndDualTrackInitSegments(t *testing.T) {
  fixture,err:=makeFMP4TestFixture(); if err!=nil { t.Fatal(err) }
  info,err:=fixture.layout.FMP4Metadata(); if err!=nil { t.Fatal(err) }
  if info.VideoTrackID!=1 || info.AudioTrackID!=2 || info.GOPCount!=2 { t.Fatalf("unexpected metadata: %+v",info) }
  if len(info.GOPs)!=2 || info.GOPs[0].Index!=0 || info.GOPs[1].Index!=1 ||
    info.GOPs[0].EndSec<=info.GOPs[0].StartSec || info.GOPs[1].EndSec<=info.GOPs[1].StartSec ||
    info.GOPs[1].StartSec<info.GOPs[0].EndSec-0.01 {
    t.Fatalf("invalid seekable GOP timeline: %+v",info.GOPs)
  }
  if !strings.HasPrefix(info.VideoCodec,"hvc1.") || info.AudioCodec!="mp4a.40.2" { t.Fatalf("unexpected codecs: %+v",info) }
  if math.Abs(info.AudioEditOffsetSeconds-float64(2048)/44100)>1e-9 { t.Fatalf("audio edit offset = %f",info.AudioEditOffsetSeconds) }
  if info.AudioRollDistance!=-1 { t.Fatalf("audio roll distance = %d",info.AudioRollDistance) }
  init,err:=fixture.layout.BuildFMP4InitSegments(); if err!=nil { t.Fatal(err) }
  for name,data:=range map[string][]byte{"video":init.VideoInit,"audio":init.AudioInit} {
    if fmp4FindTopLevel(data,"ftyp")==nil||fmp4FindTopLevel(data,"moov")==nil { t.Fatalf("%s init missing ftyp/moov",name) }
    moov:=fmp4FindTopLevel(data,"moov")
    if moov.find("mvex","trex")==nil { t.Fatalf("%s init missing mvex/trex",name) }
    tracks:=0; for _,child:=range moov.children(0){if child.typ=="trak"{tracks++}}
    if tracks!=1 { t.Fatalf("%s init contains %d tracks, want 1",name,tracks) }
    stsd:=moov.find("trak","mdia","minf","stbl","stsd"); if stsd==nil { t.Fatalf("%s init missing stsd",name) }
    sampleEntry,ok:=parseBox(stsd.buf,stsd.bodyAt+8,stsd.end); if !ok { t.Fatalf("%s init has invalid stsd entry",name) }
    wantEntry:="hvc1"; if name=="audio" { wantEntry="mp4a" }; if sampleEntry.typ!=wantEntry { t.Fatalf("%s init sample entry is %s, want %s",name,sampleEntry.typ,wantEntry) }
    if bytes.Contains(data,[]byte("sinf"))||bytes.Contains(data,[]byte("senc"))||bytes.Contains(data,[]byte("saiz"))||bytes.Contains(data,[]byte("saio")) { t.Fatalf("%s init retained CENC boxes",name) }
    stbl:=moov.find("trak","mdia","minf","stbl"); if stbl==nil { t.Fatalf("%s init missing stbl",name) }
    stsz:=stbl.find("stsz"); if stsz==nil||be32(stsz.buf,stsz.bodyAt+8)!=0 { t.Fatalf("%s init sample table is not empty",name) }
  }
  hvcc:=moovBoxEntryHVCC(fixture.layout.fmp4Moov); if hvcc==nil { t.Fatal("missing hvcC in normalized moov") }; if hvcc.bodyCount()<13 || hvcc.buf[hvcc.bodyAt+12]>=186 { t.Fatalf("HEVC level was not normalized: %d",hvcc.buf[hvcc.bodyAt+12]) }
  if original:=moovBoxEntryHVCC(fixture.layout.moov); original==nil || original.buf[original.bodyAt+12]!=186 {
    t.Fatal("shared source moov must remain unchanged after fMP4 normalization")
  }
}

func TestFMP4GopEndUsesOwnSamplesNotNextIDRCTTS(t *testing.T) {
	samples := []fmp4Sample{
		{decodeTime: 0, duration: 3000, composition: 0, sync: true},
		{decodeTime: 3000, duration: 3000, composition: 0, sync: false},
		{decodeTime: 6000, duration: 3000, composition: 6000, sync: true},
		{decodeTime: 9000, duration: 3000, composition: -3000, sync: false},
	}
	start0, end0 := gopPresentationWindow(samples, 0, 2)
	start1, end1 := gopPresentationWindow(samples, 2, 4)
	if start0 != 0 || end0 != 6000 {
		t.Fatalf("GOP 0 window = [%d,%d], want [0,6000]", start0, end0)
	}
	if start1 != 6000 || end1 != 15000 {
		t.Fatalf("GOP 1 window = [%d,%d], want [6000,15000]", start1, end1)
	}
}

func TestFMP4SecondGOPUsesItsOwnPresentationWindow(t *testing.T) {
  fixture, err := makeFMP4TestFixture()
  if err != nil { t.Fatal(err) }
  result, err := fixture.layout.BuildFMP4GopSegments(1, func(offset, count int64) ([]byte, error) {
    if offset < 0 || count < 0 || offset > int64(len(fixture.file)) || count > int64(len(fixture.file))-offset {
      return nil, fmt.Errorf("range out of bounds")
    }
    return append([]byte(nil), fixture.file[offset:offset+count]...), nil
  })
  if err != nil { t.Fatal(err) }
  info, err := fixture.layout.FMP4Metadata()
  if err != nil { t.Fatal(err) }
  if result.VideoSamples != 2 || result.AudioSamples < 1 {
    t.Fatalf("unexpected second GOP samples: %+v", result)
  }
  expected := info.GOPs[1]
  if math.Abs(result.StartSec-expected.StartSec) > 1e-9 || math.Abs(result.EndSec-expected.EndSec) > 1e-9 {
    t.Fatalf("second GOP timeline differs: segment=[%f,%f] index=[%f,%f]", result.StartSec, result.EndSec, expected.StartSec, expected.EndSec)
  }
  videoMdat := fmp4FindTopLevel(result.VideoSegment, "mdat")
  if videoMdat == nil { t.Fatal("second GOP video mdat is missing") }
  want := append(append([]byte(nil), fixture.video[2]...), fixture.video[3]...)
  if !bytes.Equal(videoMdat.buf[videoMdat.bodyAt:videoMdat.end], want) {
    t.Fatal("second GOP video samples do not match source samples")
  }
  audioMdat := fmp4FindTopLevel(result.AudioSegment, "mdat")
  if audioMdat == nil { t.Fatal("last GOP audio mdat is missing") }
  audioPayload := audioMdat.buf[audioMdat.bodyAt:audioMdat.end]
  if !bytes.HasSuffix(audioPayload, fixture.audio[len(fixture.audio)-1]) {
    t.Fatal("last GOP audio segment omitted the final source audio sample")
  }
}

func TestFMP4FirstGOPCreatesSignedVideoFragmentAndAudioFragment(t *testing.T) {
  fixture,err:=makeFMP4TestFixture(); if err!=nil { t.Fatal(err) }
  result,err:=fixture.layout.BuildFMP4GopSegments(0,func(offset,count int64)([]byte,error){
    if offset<0||count<0||offset>int64(len(fixture.file))||count>int64(len(fixture.file))-offset{return nil,fmt.Errorf("range out of bounds")}
    return append([]byte(nil),fixture.file[offset:offset+count]...),nil
  }); if err!=nil { t.Fatal(err) }
  if result.VideoSamples!=2 || result.AudioSamples!=5 || result.RangeRequests==0 || result.RangeBytes<=0 { t.Fatalf("unexpected first GOP result: %+v",result) }
  for name,data:=range map[string][]byte{"video":result.VideoSegment,"audio":result.AudioSegment} {
    moof:=fmp4FindTopLevel(data,"moof"); mdat:=fmp4FindTopLevel(data,"mdat"); if moof==nil||mdat==nil { t.Fatalf("%s media segment missing moof/mdat",name) }
    traf:=moof.find("traf"); trun:=traf.find("trun"); if trun==nil { t.Fatalf("%s media segment missing trun",name) }
    if trun.buf[trun.bodyAt]!=1 { t.Fatalf("%s trun version = %d, want version 1",name,trun.buf[trun.bodyAt]) }
    flags:=uint32(be32(trun.buf,trun.bodyAt))&0xffffff
    if flags&0x000800==0 || flags&0x000400==0 || flags&0x000001==0 { t.Fatalf("%s trun flags = %#x",name,flags) }
    if name=="video" {
      composition:=int32(uint32(be32(trun.buf,trun.bodyAt+24))); if composition!=-100 { t.Fatalf("signed composition offset = %d",composition) }
      firstFlags:=uint32(be32(trun.buf,trun.bodyAt+20)); secondFlags:=uint32(be32(trun.buf,trun.bodyAt+36))
      if firstFlags&0x00010000!=0 { t.Fatalf("first video sample should be sync: %#x",firstFlags) }
      if secondFlags&0x00010000==0 { t.Fatalf("second video sample should be non-sync: %#x",secondFlags) }
      expected:=append(append([]byte(nil),fixture.video[0]...),fixture.video[1]...)
      if !bytes.Equal(mdat.buf[mdat.bodyAt:mdat.end],expected) { t.Fatal("video mdat sample bytes differ from original samples") }
    } else {
      expected:=append(append(append(append(append([]byte(nil),fixture.audio[0]...),fixture.audio[1]...),fixture.audio[2]...),fixture.audio[3]...),fixture.audio[4]...)
      if !bytes.Equal(mdat.buf[mdat.bodyAt:mdat.end],expected) { t.Fatal("audio mdat sample bytes differ from selected samples") }
      sbgp:=traf.find("sbgp"); if sbgp==nil || fourCC(sbgp.buf[sbgp.bodyAt+4:sbgp.bodyAt+8])!="roll" { t.Fatal("audio media segment did not retain roll sample-group semantics") }
    }
  }
}

func TestFMP4HEVCCodecStringUsesReversedCompatibilityAndDottedConstraints(t *testing.T) {
	entryBytes := makeHEVCTestSampleEntry()
	entry, ok := parseBox(entryBytes, 0, len(entryBytes))
	if !ok { t.Fatal("failed to parse synthetic HEVC sample entry") }
	hvcc := findEntryChild(entry, 78, "hvcC")
	if hvcc == nil || hvcc.bodyCount() < 23 { t.Fatal("synthetic HEVC entry lacks hvcC") }
	b := hvcc.buf[hvcc.bodyAt:hvcc.end]
	b[1] = 1
	binary.BigEndian.PutUint32(b[2:6], 0x40000000)
	copy(b[6:12], []byte{0xB0,0x00,0x00,0x00,0x00,0x01})
	b[12] = 93
	got, err := fmp4CodecString(entry)
	if err != nil { t.Fatal(err) }
	want := "hvc1.1.2.L93.B0.00.00.00.00.01"
	if got != want { t.Fatalf("HEVC codec string = %q, want %q", got, want) }
}

func TestFMP4AACCodecStringReadsAudioObjectTypeFromESDS(t *testing.T) {
	entryHeader := make([]byte, 28)
	binary.BigEndian.PutUint16(entryHeader[6:8], 1)
	binary.BigEndian.PutUint16(entryHeader[16:18], 2)
	binary.BigEndian.PutUint16(entryHeader[18:20], 16)
	binary.BigEndian.PutUint32(entryHeader[24:28], 44100<<16)
	decoderConfig := make([]byte, 13)
	decoderConfig[0], decoderConfig[1] = 0x40, 0x15
	decoderSpecific := []byte{0x05,0x02,0x28,0x10}
	decoderConfig = append(decoderConfig, decoderSpecific...)
	decoderDescriptor := append([]byte{0x04,byte(len(decoderConfig))}, decoderConfig...)
	esBody := append([]byte{0x00,0x01,0x00}, decoderDescriptor...)
	esBody = append(esBody, []byte{0x06,0x01,0x02}...)
	esDescriptor := append([]byte{0x03,byte(len(esBody))}, esBody...)
	esds := fullBox("esds", esDescriptor)
	sinf := makeBox("sinf", makeBox("frma", []byte("mp4a")))
	entryBytes := makeBox("enca", append(append(entryHeader, esds...), sinf...))
	entry, ok := parseBox(entryBytes, 0, len(entryBytes))
	if !ok { t.Fatal("failed to parse synthetic AAC sample entry") }
	got, err := fmp4CodecString(entry)
	if err != nil { t.Fatal(err) }
	if got != "mp4a.40.5" { t.Fatalf("AAC codec string = %q, want mp4a.40.5", got) }
}



func TestFMP4SilentTailGopReturnsEmptyAudioSegment(t *testing.T) {
	fixture, err := makeFMP4TestFixture()
	if err != nil { t.Fatal(err) }
	tracks, err := fixture.layout.parseFMP4Tracks()
	if err != nil { t.Fatal(err) }
	_, audio := pickFMP4Tracks(tracks)
	audio.samples = audio.samples[:2]
	result, err := fixture.layout.BuildFMP4GopSegments(1, func(offset, count int64) ([]byte, error) {
		if offset < 0 || count < 0 || offset > int64(len(fixture.file)) || count > int64(len(fixture.file))-offset {
			return nil, fmt.Errorf("range out of bounds")
		}
		return append([]byte(nil), fixture.file[offset:offset+count]...), nil
	})
	if err != nil { t.Fatalf("silent tail GOP should not fail: %v", err) }
	if result.AudioSamples != 0 || len(result.AudioSegment) != 0 {
		t.Fatalf("expected empty tail audio segment, got samples=%d bytes=%d", result.AudioSamples, len(result.AudioSegment))
	}
}


func TestFMP4VideoEditOffsetAdjustsGOPTimelineAndDuration(t *testing.T) {
	editOffset := int32(1000)
	trakBytes := makeFMP4TestTrack(
		1, "vide", 90000, [][]byte{{0x10, 0x11}}, []int64{0},
		makeHEVCTestSampleEntry(), 3000, []int32{0}, []uint32{1}, &editOffset,
	)
	trak, ok := parseBox(trakBytes, 0, len(trakBytes))
	if !ok {
		t.Fatal("failed to parse synthetic video track")
	}
	track, err := parseFMP4Track(trak)
	if err != nil {
		t.Fatal(err)
	}
	if track == nil || track.editOffset != int64(editOffset) {
		t.Fatalf("video edit offset = %+v, want %d", track, editOffset)
	}
	info := buildFMP4Info([]*fmp4Track{track})
	wantDuration := float64(2000) / 90000
	if math.Abs(info.DurationSeconds-wantDuration) > 1e-9 {
		t.Fatalf("video duration = %.9f, want %.9f", info.DurationSeconds, wantDuration)
	}
	if len(info.GOPs) != 1 || math.Abs(info.GOPs[0].StartSec) > 1e-9 ||
		math.Abs(info.GOPs[0].EndSec-wantDuration) > 1e-9 {
		t.Fatalf("video GOP timeline = %+v, want [0, %.9f]", info.GOPs, wantDuration)
	}
}

func TestParseEditMediaTimeSkipsEmptyEditEntries(t *testing.T) {
	emptyEntry := make([]byte, 12)
	binary.BigEndian.PutUint32(emptyEntry[0:4], 1024)
	binary.BigEndian.PutUint32(emptyEntry[4:8], ^uint32(0)) // media_time == -1
	binary.BigEndian.PutUint32(emptyEntry[8:12], 0x00010000)
	mediaEntry := make([]byte, 12)
	binary.BigEndian.PutUint32(mediaEntry[0:4], 4000)
	binary.BigEndian.PutUint32(mediaEntry[4:8], 2048)
	binary.BigEndian.PutUint32(mediaEntry[8:12], 0x00010000)
	body := append(u32(2), emptyEntry...)
	body = append(body, mediaEntry...)
	trakBytes := makeBox("trak", makeBox("edts", fullBox("elst", body)))
	trak, ok := parseBox(trakBytes, 0, len(trakBytes))
	if !ok { t.Fatal("failed to parse synthetic edit list") }
	if got := parseEditMediaTime(trak, 44100); got != 2048 {
		t.Fatalf("edit offset = %d, want 2048 after skipping empty edit", got)
	}
}

func TestFMP4InitSegmentDurationsAreZeroed(t *testing.T) {
	fixture, err := makeFMP4TestFixture()
	if err != nil { t.Fatal(err) }
	init, err := fixture.layout.BuildFMP4InitSegments()
	if err != nil { t.Fatal(err) }
	for name, data := range map[string][]byte{"video": init.VideoInit, "audio": init.AudioInit} {
		moov := fmp4FindTopLevel(data, "moov")
		if moov == nil { t.Fatalf("%s init is missing moov", name) }
		mvhd := moov.find("mvhd")
		if mvhd == nil || be32(mvhd.buf, mvhd.bodyAt+16) != 0 {
			t.Fatalf("%s init mvhd duration was not zeroed", name)
		}
		trak := moov.find("trak")
		if trak == nil { t.Fatalf("%s init is missing trak", name) }
		tkhd := trak.find("tkhd")
		if tkhd == nil || be32(tkhd.buf, tkhd.bodyAt+20) != 0 {
			t.Fatalf("%s init tkhd duration was not zeroed", name)
		}
		mdia := trak.find("mdia")
		mdhd := mdia.find("mdhd")
		if mdhd == nil || be32(mdhd.buf, mdhd.bodyAt+16) != 0 {
			t.Fatalf("%s init mdhd duration was not zeroed", name)
		}
		if name == "audio" {
			edts := trak.find("edts")
			if edts == nil { t.Fatalf("%s init lost its source edit list", name) }
			elst := edts.find("elst")
			if elst == nil || be32(elst.buf, elst.bodyAt+8) != 0 {
				t.Fatalf("%s init non-empty elst duration was not zeroed", name)
			}
		}
	}
}

func TestConcurrentFMP4MetadataAndDecryptKeepMoovImmutable(t *testing.T) {
	fixture, err := makeFMP4TestFixture()
	if err != nil {
		t.Fatal(err)
	}
	layout := fixture.layout
	original := append([]byte(nil), layout.moov...)

	var wg sync.WaitGroup
	errors := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 20; n++ {
				if _, err := layout.parseFMP4Tracks(); err != nil {
					errors <- err
					return
				}
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 20; n++ {
				buf := make([]byte, len(original))
				layout.Decrypt(buf, layout.moovOffset)
			}
		}()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	if !bytes.Equal(layout.moov, original) {
		t.Fatal("fMP4 normalization mutated the shared Layout moov metadata")
	}
}
