package dashingest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	mp4 "github.com/abema/go-mp4"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// A SegmentBase representation is one file on the origin. Discovery reads its
// sidx over a Range request and turns each referenced subsegment into a task
// addressed by byte offset, so nothing here is exercised without an origin that
// honours Range.

// sbInitSize is how many bytes of the single file the init (moov) occupies;
// the sidx follows it.
const sbInitSize = 200

// segmentBaseFile builds a single-file representation: init bytes, then a real
// sidx describing sizes, then filler standing in for the media.
func segmentBaseFile(t *testing.T, sizes ...uint32) (file []byte, idxStart, idxEnd uint64) {
	t.Helper()

	refs := make([]mp4.SidxReference, 0, len(sizes))
	for _, s := range sizes {
		refs = append(refs, mp4.SidxReference{
			ReferencedSize: s, SubsegmentDuration: 90000, StartsWithSAP: true, SAPType: 1,
		})
	}
	sidx := &mp4.Sidx{Timescale: 90000, ReferenceCount: uint16(len(refs)), References: refs}

	var payload bytes.Buffer
	if _, err := mp4.Marshal(&payload, sidx, mp4.Context{}); err != nil {
		t.Fatalf("marshal sidx: %v", err)
	}
	box := binary.BigEndian.AppendUint32(nil, uint32(8+payload.Len()))
	box = append(box, 's', 'i', 'd', 'x')
	box = append(box, payload.Bytes()...)

	file = append(file, bytes.Repeat([]byte{'I'}, sbInitSize)...)
	idxStart = uint64(len(file))
	file = append(file, box...)
	idxEnd = uint64(len(file)) - 1

	var media int
	for _, s := range sizes {
		media += int(s)
	}
	file = append(file, bytes.Repeat([]byte{'M'}, media)...)
	return file, idxStart, idxEnd
}

// rangeOrigin serves one file and honours Range, recording what was asked for.
type rangeOrigin struct {
	mu     sync.Mutex
	ranges []string
}

func startRangeOrigin(t *testing.T, file []byte, rec *rangeOrigin) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := r.Header.Get("Range")
		rec.mu.Lock()
		rec.ranges = append(rec.ranges, hdr)
		rec.mu.Unlock()

		var start, end uint64
		if _, err := fmt.Sscanf(hdr, "bytes=%d-%d", &start, &end); err != nil {
			w.Write(file)
			return
		}
		if end >= uint64(len(file)) {
			end = uint64(len(file)) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(file)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(file[start : end+1])
	}))
	t.Cleanup(srv.Close)
	return srv
}

func segmentBaseWatcher(t *testing.T) *Watcher {
	t.Helper()
	return NewWatcher(config.Config{}, "ch", nil, index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}), queue.NewBroker(0))
}

func parseMPD(t *testing.T, raw string) *imdp.ParsedMPD {
	t.Helper()
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse MPD: %v", err)
	}
	return p
}

func segmentBaseMPDFor(fileURL string, idxStart, idxEnd uint64) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT12S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
  <Period id="p0">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <BaseURL>%s</BaseURL>
        <SegmentBase timescale="90000" indexRange="%d-%d">
          <Initialization range="0-%d"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, fileURL, idxStart, idxEnd, sbInitSize-1)
}

// The whole path: fetch the sidx over Range, parse it, and turn each reference
// into a task pointing at the right bytes of the same file.
func TestDiscoverTasksReadsSegmentBaseIndexesFromTheOrigin(t *testing.T) {
	file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000, 1500)
	rec := &rangeOrigin{}
	origin := startRangeOrigin(t, file, rec)

	p := parseMPD(t, segmentBaseMPDFor(origin.URL+"/video.mp4", idxStart, idxEnd))
	w := NewWatcher(config.Config{Origin: config.OriginConfig{SourceURL: origin.URL + "/manifest.mpd"}},
		"ch", nil, index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}), queue.NewBroker(0))

	tasks := w.discoverTasks(context.Background(), p, time.Now(), nil).tasks

	if len(tasks) != 3 {
		t.Fatalf("got %d tasks, want one per sidx reference (3)", len(tasks))
	}
	mediaStart := idxEnd + 1
	if tasks[0].RangeStart != mediaStart || tasks[0].InitRangeEnd != sbInitSize-1 ||
		!strings.HasSuffix(tasks[0].URL, "/video.mp4") {
		t.Errorf("first task = %+v, want media from byte %d of video.mp4 with init 0-%d",
			tasks[0], mediaStart, sbInitSize-1)
	}
	// The sidx must have been fetched as a range, not by pulling the whole file.
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if want := fmt.Sprintf("bytes=%d-%d", idxStart, idxEnd); len(rec.ranges) == 0 || rec.ranges[0] != want {
		t.Errorf("requests = %v, want the first to be %q: the index must be fetched by range", rec.ranges, want)
	}
}

// A representation whose index cannot be addressed is left out of the
// fetches, not fatal: the watcher keeps serving the representations that do
// work.
func TestSegmentBaseFetchesLeavesOutWhatIsNotAddressable(t *testing.T) {
	_, idxStart, idxEnd := segmentBaseFile(t, 500)
	base := segmentBaseMPDFor("", idxStart, idxEnd)

	tests := []struct {
		name string
		mpd  string
		// mpdBase is where the manifest itself was fetched from. A rep with no
		// BaseURL of its own resolves against it, so only an empty one leaves a
		// representation with nothing to address.
		mpdBase string
	}{
		{name: "malformed indexRange",
			mpd:     strings.Replace(segmentBaseMPDFor("http://origin/video.mp4", 0, 0), `indexRange="0-0"`, `indexRange="not-a-range"`, 1),
			mpdBase: "http://origin/manifest.mpd"},
		{name: "nothing to resolve the file against",
			mpd: strings.Replace(base, "<BaseURL></BaseURL>", "", 1)},
		{name: "a SegmentTemplate representation is not SegmentBase's",
			mpd: `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT12S" minBufferTime="PT2S">
  <Period id="p0" duration="PT12S">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <SegmentTemplate timescale="1000" duration="2000" startNumber="1"
                       initialization="init.mp4" media="v0_$Number%09d$.m4s"/>
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360"/>
    </AdaptationSet>
  </Period>
</MPD>`,
			mpdBase: "http://origin/manifest.mpd"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := parseMPD(t, tc.mpd)
			if fs := segmentBaseFetches(p, tc.mpdBase, "ch"); len(fs) != 0 {
				t.Errorf("fetches = %+v, want none: this representation is not addressable by SegmentBase", fs)
			}
		})
	}
}
