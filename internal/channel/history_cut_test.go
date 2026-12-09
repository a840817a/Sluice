package channel

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

var (
	cutNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cutOld = cutNow.Add(-1000 * time.Hour)
)

// segRun is count timed segments numbered from first, dur seconds each and
// back to back from start, 1000 bytes each, last modified long ago.
func segRun(first uint64, count int, start, dur float64) []cutSeg {
	segs := make([]cutSeg, count)
	for k := range segs {
		s := start + float64(k)*dur
		segs[k] = cutSeg{SegNo: first + uint64(k), Timed: true, Start: s, End: s + dur,
			InIndex: true, Size: 1000, ModTime: cutOld}
	}
	return segs
}

// untimed is files the index lacks, numbered nos.
func untimed(nos ...uint64) []cutSeg {
	segs := make([]cutSeg, len(nos))
	for k, no := range nos {
		segs[k] = cutSeg{SegNo: no, Size: 1000, ModTime: cutOld}
	}
	return segs
}

func mkRep(kind cutKind, runs ...[]cutSeg) cutRep {
	return cutRep{Kind: kind, Segs: slices.Concat(runs...)}
}

// sized sets every segment's Size.
func sized(segs []cutSeg, size int64) []cutSeg {
	for i := range segs {
		segs[i].Size = size
	}
	return segs
}

// edit changes the segment numbered no.
func edit(segs []cutSeg, no uint64, f func(*cutSeg)) []cutSeg {
	for i := range segs {
		if segs[i].SegNo == no {
			f(&segs[i])
			return segs
		}
	}
	panic(fmt.Sprintf("no segment %d", no))
}

func modifiedAgo(d time.Duration) func(*cutSeg) {
	return func(s *cutSeg) { s.ModTime = cutNow.Add(-d) }
}

// nums is a..b inclusive.
func nums(a, b uint64) []uint64 {
	var out []uint64
	for n := a; n <= b; n++ {
		out = append(out, n)
	}
	return out
}

func none() []uint64 { return nil }

// keptNumbers is the numbers a plan keeps, per period and rep.
func keptNumbers(in cutInput, plan cutPlan) [][][]uint64 {
	out := make([][][]uint64, len(in.Periods))
	for p, per := range in.Periods {
		out[p] = make([][]uint64, len(per.Reps))
		for x, rep := range per.Reps {
			for _, s := range rep.Segs[plan.Periods[p].Delete[x]:] {
				out[p][x] = append(out[p][x], s.SegNo)
			}
		}
	}
	return out
}

type cutRow struct {
	name   string
	in     cutInput
	kept   [][][]uint64 // per period, per rep: the numbers that stay
	whole  []bool
	over   bool
	starts bool // the last period's reps keep first segments that start equal
}

func period(listed bool, reps ...cutRep) cutPeriod { return cutPeriod{Listed: listed, Reps: reps} }

func input(maxAge, floor time.Duration, excess int64, periods ...cutPeriod) cutInput {
	return cutInput{Periods: periods, MaxAge: maxAge, Floor: floor, Excess: excess, Now: cutNow}
}

const sec = time.Second

func cutRows() []cutRow {
	rewound := func() []cutSeg { return slices.Concat(segRun(1, 10, 900000, 2), segRun(11, 10, 0, 2)) }
	jumped := func() []cutSeg { return slices.Concat(segRun(1, 1000, 0, 2), segRun(1001, 100, 38000, 2)) }
	plain := func() []cutSeg { return segRun(0, 300, 0, 2) }
	return []cutRow{
		{name: "well-behaved video, audio and text keep their newest 200 s, starting equal",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, plain()), mkRep(cutAudio, plain()), mkRep(cutText, plain()))),
			kept:   [][][]uint64{{nums(200, 299), nums(200, 299), nums(200, 299)}},
			whole:  []bool{false},
			starts: true},
		{name: "rewind after an encoder restart: only pre-rewind numbers past 30 s go",
			in: input(30*sec, 10*sec, 0, period(true,
				mkRep(cutVideo, rewound()), mkRep(cutAudio, rewound()), mkRep(cutText, rewound()))),
			kept:  [][][]uint64{{nums(6, 20), nums(6, 20), nums(6, 20)}},
			whole: []bool{false}},
		{name: "forward jump: 2200 s of media under a 1 h limit, nothing goes",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, jumped()), mkRep(cutAudio, jumped()))),
			kept:  [][][]uint64{{nums(1, 1100), nums(1, 1100)}},
			whole: []bool{false}},
		{name: "lagging rendition: audio 3 h behind keeps its own newest 200 s",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, segRun(0, 300, 10800, 2)), mkRep(cutAudio, segRun(0, 400, 0, 2)))),
			kept:  [][][]uint64{{nums(200, 299), nums(300, 399)}},
			whole: []bool{false}},
		{name: "lagging rendition under the byte rule: audio is cut no deeper than video",
			in: input(0, 60*sec, 50*1000, period(true,
				mkRep(cutVideo, segRun(0, 300, 10800, 2)), mkRep(cutAudio, sized(segRun(0, 300, 0, 2), 100)))),
			kept:  [][][]uint64{{nums(46, 299), nums(46, 299)}},
			whole: []bool{false}},
		{name: "text on an epoch behind under the byte rule is cut no deeper than video",
			in: input(0, 60*sec, 50*1000, period(true,
				mkRep(cutVideo, segRun(0, 300, 1e6, 2)), mkRep(cutAudio, segRun(0, 300, 1e6, 2)),
				mkRep(cutText, sized(plain(), 10)))),
			kept:  [][][]uint64{{nums(25, 299), nums(25, 299), nums(25, 299)}},
			whole: []bool{false}},
		{name: "text on an epoch ahead under the byte rule loses nothing",
			in: input(0, 60*sec, 50*1000, period(true,
				mkRep(cutVideo, plain()), mkRep(cutAudio, plain()),
				mkRep(cutText, sized(segRun(0, 300, 1e7, 2), 10)))),
			kept:  [][][]uint64{{nums(25, 299), nums(25, 299), nums(0, 299)}},
			whole: []bool{false}},
		{name: "text on an epoch behind keeps its newest 200 s",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, segRun(0, 300, 1e6, 2)), mkRep(cutAudio, segRun(0, 300, 1e6, 2)),
				mkRep(cutText, plain()))),
			kept:  [][][]uint64{{nums(200, 299), nums(200, 299), nums(200, 299)}},
			whole: []bool{false}},
		{name: "text on an epoch ahead loses nothing",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, plain()), mkRep(cutAudio, plain()), mkRep(cutText, segRun(0, 300, 1e7, 2)))),
			kept:  [][][]uint64{{nums(200, 299), nums(200, 299), nums(0, 299)}},
			whole: []bool{false}},
		{name: "track with 50 numbers missing keeps 100 s more",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, segRun(0, 250, 0, 2), segRun(300, 50, 600, 2)),
				mkRep(cutAudio, segRun(0, 350, 0, 2)))),
			kept:  [][][]uint64{{slices.Concat(nums(200, 249), nums(300, 349)), nums(200, 349)}},
			whole: []bool{false}},
		{name: "untimed track: kept whole in the newest period, gone at T = +Inf",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, segRun(0, 10, 0, 2)), mkRep(cutAudio, untimed(0, 1, 2, 3, 4))),
				period(true, mkRep(cutVideo, plain()), mkRep(cutAudio, untimed(0, 1, 2, 3, 4)))),
			kept:  [][][]uint64{{none(), none()}, {nums(200, 299), nums(0, 4)}},
			whole: []bool{true, false}},
		{name: "untimed inside a run goes with the timed after it; trailing untimed stay",
			in: input(10*sec, 0, 0, period(true,
				mkRep(cutVideo, segRun(1, 2, 0, 2), untimed(3), segRun(4, 17, 6, 2), untimed(21, 22)))),
			kept:  [][][]uint64{{nums(16, 22)}},
			whole: []bool{false}},
		{name: "untimed at the end of the aged run stays",
			in: input(33*sec, 0, 0, period(true,
				mkRep(cutVideo, segRun(1, 2, 0, 2), untimed(3), segRun(4, 17, 6, 2), untimed(21, 22)))),
			kept:  [][][]uint64{{nums(3, 22)}},
			whole: []bool{false}},
		{name: "multi-period carry: the newer period's 200 s count, the gap between does not",
			in: input(300*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, segRun(0, 100, 0, 2)), mkRep(cutAudio, segRun(0, 100, 0, 2))),
				period(true, mkRep(cutVideo, segRun(0, 100, 1e6, 2)), mkRep(cutAudio, segRun(0, 100, 1e6, 2)))),
			kept:  [][][]uint64{{nums(50, 99), nums(50, 99)}, {nums(0, 99), nums(0, 99)}},
			whole: []bool{false, false}},
		{name: "a listed period keeps its newest segment",
			in: input(200*sec, 60*sec, 0,
				period(true, mkRep(cutVideo, segRun(0, 10, 0, 2)), mkRep(cutAudio, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{{9}, {9}}, {nums(200, 299)}},
			whole: []bool{false, false}},
		{name: "an unlisted period goes whole",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, segRun(0, 10, 0, 2)), mkRep(cutAudio, segRun(0, 10, 0, 2)),
					mkRep(cutText, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{none(), none(), none()}, {nums(200, 299)}},
			whole: []bool{true, false}},
		{name: "a young file keeps an unlisted period from going whole",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, edit(segRun(0, 10, 0, 2), 5, modifiedAgo(10*sec)))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{nums(5, 9)}, {nums(200, 299)}},
			whole: []bool{false, false}},
		{name: "the floor clamps the age rule across periods",
			in: input(30*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, segRun(0, 20, 100, 2)))),
			kept:  [][][]uint64{{nums(0, 9)}, {nums(0, 19)}},
			whole: []bool{false, false}},
		{name: "MaxAge shorter than Floor acts as Floor",
			in:    input(100*sec, 300*sec, 0, period(true, mkRep(cutVideo, plain()), mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{nums(150, 299), nums(150, 299)}},
			whole: []bool{false}},
		{name: "MaxAge shorter than Floor: a file modified within Floor stays (SPEC: guard is max(MaxAge, Floor))",
			in: input(100*sec, 300*sec, 0, period(true,
				mkRep(cutVideo, edit(plain(), 120, modifiedAgo(200*sec))), mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{nums(120, 299), nums(150, 299)}},
			whole: []bool{false}},
		{name: "byte position: the first reference End whose cut frees Excess",
			in: input(0, 60*sec, 55000, period(true,
				mkRep(cutVideo, plain()), mkRep(cutAudio, sized(plain(), 100)))),
			kept:  [][][]uint64{{nums(50, 299), nums(50, 299)}},
			whole: []bool{false}},
		{name: "byte position: one byte more takes one position more",
			in: input(0, 60*sec, 55001, period(true,
				mkRep(cutVideo, plain()), mkRep(cutAudio, sized(plain(), 100)))),
			kept:  [][][]uint64{{nums(51, 299), nums(51, 299)}},
			whole: []bool{false}},
		{name: "the floor clamps the byte rule, and OverLimit says so",
			in:    input(0, 60*sec, 1e9, period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{nums(270, 299)}},
			whole: []bool{false},
			over:  true},
		{name: "the byte rule takes older periods first",
			in: input(0, 60*sec, 12000,
				period(false, mkRep(cutVideo, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{none()}, {nums(2, 299)}},
			whole: []bool{true, false}},
		{name: "the byte rule takes a period with no reference whole",
			in: input(0, 60*sec, 5000,
				period(false, mkRep(cutText, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{none()}, {nums(0, 299)}},
			whole: []bool{true, false}},
		{name: "a young file inside an old prefix keeps itself and all after it",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, edit(plain(), 100, modifiedAgo(10*sec))), mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{nums(100, 299), nums(200, 299)}},
			whole: []bool{false}},
		{name: "inside nByte the mtime guard is Floor",
			in: input(0, 60*sec, 50000, period(true,
				mkRep(cutVideo, edit(edit(plain(), 10, modifiedAgo(100*sec)), 20, modifiedAgo(30*sec))))),
			kept:  [][][]uint64{{nums(20, 299)}},
			whole: []bool{false}},
		{name: "outside nByte the mtime guard is MaxAge",
			in: input(200*sec, 60*sec, 50000, period(true,
				mkRep(cutVideo, edit(edit(plain(), 30, modifiedAgo(100*sec)), 120, modifiedAgo(100*sec))))),
			kept:  [][][]uint64{{nums(120, 299)}},
			whole: []bool{false}},
		{name: "Gone files free nothing and no mtime guards them",
			in: input(0, 60*sec, 55000, period(true,
				mkRep(cutVideo, gone(plain(), 0, 9)), mkRep(cutAudio, sized(plain(), 100)))),
			kept:  [][][]uint64{{nums(60, 299), nums(60, 299)}},
			whole: []bool{false}},
		{name: "a zero ModTime counts as just modified",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, edit(plain(), 5, func(s *cutSeg) { s.ModTime = time.Time{} })),
				mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{nums(5, 299), nums(200, 299)}},
			whole: []bool{false}},
		{name: "no reference, carry past MaxAge: the period goes",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutText, segRun(0, 10, 0, 2)), mkRep(cutOther, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{none(), none()}, {nums(200, 299)}},
			whole: []bool{true, false}},
		{name: "no reference, carry short of MaxAge: the period stays whatever its own age",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutText, segRun(0, 200, 0, 2))),
				period(true, mkRep(cutVideo, segRun(0, 50, 0, 2)))),
			kept:  [][][]uint64{{nums(0, 199)}, {nums(0, 49)}},
			whole: []bool{false, false}},
		{name: "a period with no Representation is never whole",
			in: input(200*sec, 60*sec, 0,
				period(false), period(true), period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{}, {}, {nums(200, 299)}},
			whole: []bool{false, false, false}},
		{name: "an unlisted period of empty reps goes whole under a limit",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutVideo)), period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{none()}, {nums(200, 299)}},
			whole: []bool{true, false}},
		{name: "MaxAge 0 and Excess 0: nothing goes, nothing whole",
			in: input(0, 60*sec, 0,
				period(false, mkRep(cutVideo)),
				period(false, mkRep(cutVideo, segRun(0, 10, 0, 2))),
				period(true, mkRep(cutVideo, plain()))),
			kept:  [][][]uint64{{none()}, {nums(0, 9)}, {nums(0, 299)}},
			whole: []bool{false, false, false}},
		{name: "an empty first video is no reference: audio stays (SPEC)",
			in:    input(200*sec, 60*sec, 0, period(true, mkRep(cutVideo), mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{none(), nums(0, 299)}},
			whole: []bool{false}},
		{name: "an untimed first video is the reference and holds its period",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, untimed(0, 1, 2, 3, 4)), mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{nums(0, 4), nums(0, 299)}},
			whole: []bool{false}},
		{name: "an untimed rep in an older listed period goes by its newer period's carry, but its newest",
			in: input(200*sec, 60*sec, 0,
				period(true, mkRep(cutVideo, segRun(0, 50, 0, 2)), mkRep(cutText, untimed(0, 1, 2, 3, 4))),
				period(true, mkRep(cutVideo, plain()), mkRep(cutText, untimed(0, 1, 2, 3, 4)))),
			kept:  [][][]uint64{{nums(49, 49), nums(4, 4)}, {nums(200, 299), nums(0, 4)}},
			whole: []bool{false, false}},
		{name: "byte rule across a rewind: the pre-rewind run goes by position (SPEC)",
			in:    input(0, 10*sec, 6000, period(true, mkRep(cutVideo, rewound()))),
			kept:  [][][]uint64{{nums(7, 20)}},
			whole: []bool{false}},
		{name: "byte rule: a rep that rewinds is cut past its rewind, no deeper in its own media than the reference",
			in: input(0, 10*sec, 25000, period(true,
				mkRep(cutVideo, segRun(1, 20, 100, 2)),
				mkRep(cutAudio, segRun(1, 10, 100, 2), segRun(11, 10, 50, 2)))),
			kept:  [][][]uint64{{nums(14, 20), nums(14, 20)}},
			whole: []bool{false}},
		{name: "byte rule across a rewind takes post-rewind numbers down to the floor; a rewind blocks nothing",
			in:    input(0, 10*sec, 12000, period(true, mkRep(cutVideo, rewound()))),
			kept:  [][][]uint64{{nums(13, 20)}},
			whole: []bool{false}},
		{name: "byte rule: audio ahead of the reference, then rewinding, keeps everything (its largest End is ahead)",
			in: input(0, 0, 10000, period(true,
				mkRep(cutVideo, segRun(1, 20, 100, 2)),
				mkRep(cutAudio, segRun(1, 10, 200, 2), segRun(11, 10, 50, 2)))),
			kept:  [][][]uint64{{nums(11, 20), nums(1, 20)}},
			whole: []bool{false}},
		{name: "byte rule: End 1e12 on the oldest reference segment does not block",
			in: input(0, 60*sec, 1_000_000, period(true,
				mkRep(cutVideo, edit(segRun(1, 3000, 0, 2), 1, func(s *cutSeg) { s.End = 1e12 })))),
			kept:  [][][]uint64{{nums(1001, 3000)}},
			whole: []bool{false}},
		{name: "byte rule: an excess past a rewind's run still cuts the run and beyond",
			in: input(0, 60*sec, 1_000_000, period(true,
				mkRep(cutVideo, segRun(1, 800, 900000, 2), segRun(801, 2210, 0, 2)))),
			kept:  [][][]uint64{{nums(1001, 3010)}},
			whole: []bool{false}},

		// The rebuilt shape: after a restart an fMP4 segment adjacent by
		// number to the next ends where the next starts (store.RepLocation
		// .Segments), so a jump or a rewind of the clock becomes one
		// segment's duration.
		{name: "rebuilt: well-behaved video, audio and text keep their newest 200 s, as in session",
			in: input(200*sec, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(plain())), mkRep(cutAudio, rebuilt(plain())), mkRep(cutText, rebuilt(plain())))),
			kept:   [][][]uint64{{nums(200, 299), nums(200, 299), nums(200, 299)}},
			whole:  []bool{false},
			starts: true},
		{name: "rebuilt: forward jump, 2200 s of media under a 1 h limit, nothing goes",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(jumped())), mkRep(cutAudio, rebuilt(jumped())))),
			kept:  [][][]uint64{{nums(1, 1100), nums(1, 1100)}},
			whole: []bool{false}},
		{name: "rebuilt: a 30-minute gap with continuous numbers counts nothing",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(slices.Concat(segRun(1, 1000, 0, 2), segRun(1001, 100, 3800, 2)))))),
			kept:  [][][]uint64{{nums(1, 1100)}},
			whole: []bool{false}},
		{name: "rebuilt: rewind after an encoder restart, the rewinding segment counts 0 s",
			in: input(30*sec, 10*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(rewound())), mkRep(cutAudio, rebuilt(rewound())), mkRep(cutText, rebuilt(rewound())))),
			kept:  [][][]uint64{{nums(5, 20), nums(5, 20), nums(5, 20)}},
			whole: []bool{false}},
		{name: "rebuilt: a rewind from an epoch to 0 does not disable a 1 h limit",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(slices.Concat(segRun(1, 3000, 900000, 2), segRun(3001, 10, 0, 2)))),
				mkRep(cutAudio, rebuilt(slices.Concat(segRun(1, 3000, 900000, 2), segRun(3001, 10, 0, 2)))))),
			kept:  [][][]uint64{{nums(1210, 3010), nums(1210, 3010)}},
			whole: []bool{false}},
		{name: "rebuilt: one 30-minute gap among 80 min of 2 s segments: the gap's segment counts 0, so one more stays",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(slices.Concat(segRun(1, 1200, 0, 2), segRun(1201, 1200, 4200, 2)))))),
			kept:  [][][]uint64{{nums(600, 2400)}},
			whole: []bool{false}},
		{name: "rebuilt: a 100 s jump every 10 segments keeps at least 1 h of real media (3998 s)",
			in:    input(time.Hour, 60*sec, 0, period(true, mkRep(cutVideo, jumpEveryTenth()))),
			kept:  [][][]uint64{{nums(402, 2400)}},
			whole: []bool{false}},
		{name: "in session: a 2 s segment declaring 10 h among 1200 deletes nothing",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, edit(segRun(1, 1200, 0, 2), 600, func(s *cutSeg) { s.End = s.Start + 36000 })))),
			kept:  [][][]uint64{{nums(1, 1200)}},
			whole: []bool{false}},
		{name: "rebuilt: a rewind from a 900000 s epoch at segment 800 does not hold the reference back: 3600 s stay",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(slices.Concat(segRun(1, 800, 900000, 2), segRun(801, 2210, 0, 2)))))),
			kept:  [][][]uint64{{nums(1211, 3010)}},
			whole: []bool{false}},
		{name: "rebuilt: the same rewind at segment 1000",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(slices.Concat(segRun(1, 1000, 900000, 2), segRun(1001, 2010, 0, 2)))))),
			kept:  [][][]uint64{{nums(1211, 3010)}},
			whole: []bool{false}},
		{name: "rebuilt: the same rewind at segment 1200",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, rebuilt(slices.Concat(segRun(1, 1200, 900000, 2), segRun(1201, 1810, 0, 2)))))),
			kept:  [][][]uint64{{nums(1211, 3010)}},
			whole: []bool{false}},
		{name: "in session: End 1e12 on the oldest of 3000 segments does not block",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, edit(segRun(1, 3000, 0, 2), 1, func(s *cutSeg) { s.End = 1e12 })))),
			kept:  [][][]uint64{{nums(1201, 3000)}},
			whole: []bool{false}},
		{name: "in session: End 1e12 on the oldest of 20000 segments does not block",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, edit(segRun(1, 20000, 0, 2), 1, func(s *cutSeg) { s.End = 1e12 })))),
			kept:  [][][]uint64{{nums(18201, 20000)}},
			whole: []bool{false}},
		{name: "in session: End 1e12 at segment 500 of 6000 does not block",
			in: input(time.Hour, 60*sec, 0, period(true,
				mkRep(cutVideo, edit(segRun(1, 6000, 0, 2), 500, func(s *cutSeg) { s.End = 1e12 })),
				mkRep(cutAudio, segRun(1, 6000, 0, 2)))),
			kept:  [][][]uint64{{nums(4201, 6000), nums(4201, 6000)}},
			whole: []bool{false}},
		{name: "an unlisted period whose reference has a bogus End goes whole once its newer period's carry ages all of it",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, edit(segRun(1, 50, 0, 2), 1, func(s *cutSeg) { s.End = 1e12 })), mkRep(cutAudio, segRun(1, 50, 0, 2))),
				period(true, mkRep(cutVideo, plain()), mkRep(cutAudio, plain()))),
			kept:  [][][]uint64{{none(), none()}, {nums(200, 299), nums(200, 299)}},
			whole: []bool{true, false}},
		{name: "an unlisted period half aged, its reference rewinding, is cut by age and not whole",
			in: input(200*sec, 60*sec, 0,
				period(false, mkRep(cutVideo, segRun(1, 25, 900000, 2), segRun(26, 75, 0, 2)), mkRep(cutAudio, segRun(1, 100, 0, 2))),
				period(true, mkRep(cutVideo, segRun(0, 50, 1e6, 2)), mkRep(cutAudio, segRun(0, 50, 1e6, 2)))),
			kept:  [][][]uint64{{nums(51, 100), nums(51, 100)}, {nums(0, 49), nums(0, 49)}},
			whole: []bool{false, false}},
		{name: "alternating 2 s and 12 s: the 12 s count 0, 7 h stay under a 1 h limit, the oldest still go",
			in:    input(time.Hour, 60*sec, 0, period(true, mkRep(cutVideo, alternating2and12()))),
			kept:  [][][]uint64{{nums(401, 4000)}},
			whole: []bool{false}},
	}
}

// jumpEveryTenth is 2400 rebuilt segments of 2 s whose clock jumps 100 s
// after every tenth: 4800 s of real media.
func jumpEveryTenth() []cutSeg {
	var segs []cutSeg
	clock := 0.0
	for k := uint64(1); k <= 2400; k++ {
		segs = append(segs, cutSeg{SegNo: k, Timed: true, Start: clock, End: clock + 2, InIndex: true, Size: 1000, ModTime: cutOld})
		clock += 2
		if k%10 == 0 {
			clock += 100
		}
	}
	return rebuilt(segs)
}

// alternating2and12 is 4000 segments, 2 s and 12 s in turn: the lower
// median is 2 s, so the cap is 8 s and every 12 s segment counts 0.
func alternating2and12() []cutSeg {
	var segs []cutSeg
	clock := 0.0
	for k := uint64(1); k <= 4000; k++ {
		d := 2.0
		if k%2 == 0 {
			d = 12
		}
		segs = append(segs, cutSeg{SegNo: k, Timed: true, Start: clock, End: clock + d, InIndex: true, Size: 1000, ModTime: cutOld})
		clock += d
	}
	return segs
}

// rebuilt is segs in the shape a restart's rebuild gives them: a timed
// segment whose number is one below the next timed segment's ends where
// that one starts.
func rebuilt(segs []cutSeg) []cutSeg {
	for i := 0; i+1 < len(segs); i++ {
		if segs[i].Timed && segs[i+1].Timed && segs[i+1].SegNo == segs[i].SegNo+1 {
			segs[i].End = segs[i+1].Start
		}
	}
	return segs
}

// gone marks numbers a..b Gone, with a zero ModTime that would otherwise
// guard them.
func gone(segs []cutSeg, a, b uint64) []cutSeg {
	for i := range segs {
		if segs[i].SegNo >= a && segs[i].SegNo <= b {
			segs[i].Gone = true
			segs[i].ModTime = time.Time{}
		}
	}
	return segs
}

func TestPlanCutTable(t *testing.T) {
	for _, row := range cutRows() {
		t.Run(row.name, func(t *testing.T) {
			plan := planCut(row.in)
			if got := keptNumbers(row.in, plan); !reflect.DeepEqual(normKept(got), normKept(row.kept)) {
				t.Errorf("kept:\n got %v\nwant %v", ranges(got), ranges(row.kept))
			}
			var whole []bool
			for _, pc := range plan.Periods {
				whole = append(whole, pc.Whole)
			}
			if !reflect.DeepEqual(whole, row.whole) {
				t.Errorf("whole = %v, want %v", whole, row.whole)
			}
			if plan.OverLimit != row.over {
				t.Errorf("OverLimit = %v, want %v", plan.OverLimit, row.over)
			}
			if row.starts {
				last := len(row.in.Periods) - 1
				var starts []float64
				for x, rep := range row.in.Periods[last].Reps {
					starts = append(starts, rep.Segs[plan.Periods[last].Delete[x]].Start)
				}
				for _, s := range starts {
					if s != starts[0] {
						t.Errorf("first kept starts differ: %v", starts)
						break
					}
				}
			}
		})
	}
}

// normKept makes nil and empty rep lists compare equal.
func normKept(k [][][]uint64) [][][]uint64 {
	out := make([][][]uint64, len(k))
	for p := range k {
		out[p] = make([][]uint64, len(k[p]))
		for x := range k[p] {
			out[p][x] = append([]uint64{}, k[p][x]...)
		}
	}
	return out
}

// ranges prints kept numbers as runs, so a failure reads "200-299".
func ranges(k [][][]uint64) string {
	s := ""
	for p := range k {
		s += fmt.Sprintf("P%d[", p)
		for x, ns := range k[p] {
			if x > 0 {
				s += " | "
			}
			for i := 0; i < len(ns); {
				j := i
				for j+1 < len(ns) && ns[j+1] == ns[j]+1 {
					j++
				}
				if i > 0 {
					s += ","
				}
				s += fmt.Sprintf("%d-%d", ns[i], ns[j])
				i = j + 1
			}
		}
		s += "] "
	}
	return s
}

// --- property test ---

const cutPropertySeed = 20261209

// genCutInput builds a random input from r, and the real media of each
// segment (per period, rep, segment): the time its clock advanced, which a
// rewind, a jump or a bogus declared duration hides from End-Start. Gaps
// shorter than the cap inside a rebuilt run are never generated: they look
// exactly like media and are counted as media (ADR-0017, Known limits).
func genCutInput(r *rand.Rand) (cutInput, [][][]float64) {
	var real [][][]float64
	in := cutInput{Now: cutNow}
	if r.IntN(4) > 0 {
		in.MaxAge = time.Duration(1+r.IntN(150)) * sec
	}
	in.Floor = time.Duration(r.IntN(61)) * sec
	nPeriods := r.IntN(5)
	unlisted := r.IntN(nPeriods + 1)
	var total int64
	for p := range nPeriods {
		per := cutPeriod{Listed: p >= unlisted}
		var perReal [][]float64
		for range r.IntN(5) {
			var repReal []float64
			isRebuilt := r.IntN(3) == 0
			rep := cutRep{Kind: []cutKind{cutVideo, cutVideo, cutAudio, cutAudio, cutText, cutOther}[r.IntN(6)]}
			epoch := 0.0
			switch r.IntN(4) {
			case 0:
				epoch = float64(r.IntN(20000)) // ahead
			case 1:
				epoch = -float64(r.IntN(20000)) // behind
			case 2:
				if r.IntN(2) == 0 {
					epoch = 900000 // a large epoch a rewind falls back from
				}
			}
			allUntimed := r.IntN(12) == 0
			no := uint64(r.IntN(5))
			clock := epoch
			lastDur := 0.0
			for range r.IntN(41) {
				if r.IntN(10) == 0 {
					no += uint64(1 + r.IntN(5)) // a hole
				}
				switch r.IntN(30) {
				case 0:
					to := float64(r.IntN(10)) // rewind
					if isRebuilt && to >= clock-lastDur {
						// Rebuilt, it must start before the segment it
						// follows, or it is a small forward gap.
						to = clock - lastDur - 1 - float64(r.IntN(10))
					}
					clock = to
				case 1:
					clock += float64(1000 + r.IntN(40000)) // forward jump
				}
				dur := []float64{1, 2, 2, 2, 2.5, 4, 6}[r.IntN(7)]
				s := cutSeg{SegNo: no, Size: int64(r.IntN(5000)), InIndex: true}
				if !allUntimed && r.IntN(10) > 0 {
					s.Timed, s.Start, s.End = true, clock, clock+dur
					if !isRebuilt && r.IntN(30) == 0 {
						s.End += float64(1000 + r.IntN(40000)) // a bogus declaration
						if r.IntN(4) == 0 {
							s.End = 1e12
						}
					}
				} else {
					s.InIndex = false
				}
				clock += dur
				lastDur = dur
				repReal = append(repReal, dur)
				switch k := r.IntN(30); {
				case k == 0:
					// zero ModTime
				case k < 4:
					s.ModTime = cutNow.Add(-time.Duration(r.IntN(300)-10) * sec) // recent
				default:
					s.ModTime = cutNow.Add(-time.Duration(r.IntN(4000)) * sec)
				}
				s.Gone = r.IntN(20) == 0
				total += s.Size
				rep.Segs = append(rep.Segs, s)
				no++
			}
			if isRebuilt {
				// As a restart rebuilds it: a jump or a rewind becomes the
				// duration of the segment before it.
				rep.Segs = rebuilt(rep.Segs)
			}
			per.Reps = append(per.Reps, rep)
			perReal = append(perReal, repReal)
		}
		in.Periods = append(in.Periods, per)
		real = append(real, perReal)
	}
	if r.IntN(5) >= 2 && total > 0 {
		in.Excess = 1 + r.Int64N(total+total/5)
	}
	return in, real
}

// overlongMajority is whether at least half of segs' positive timed
// durations exceed their real media: then the lower median is itself bogus
// and the cap believes bogus durations. Real media cannot bound such a rep.
func overlongMajority(segs []cutSeg, real []float64) bool {
	positive, over := 0, 0
	for i, s := range segs {
		if d := s.End - s.Start; s.Timed && d > 0 {
			positive++
			if d > real[i] {
				over++
			}
		}
	}
	return positive > 0 && 2*over >= positive
}

// checkRealMediaKept is invariant l: under the age rule alone, the real
// media a rep keeps plus the real media of newer periods' references is at
// least min(MaxAge, all its real media plus that), unless the rep or a
// newer reference has a majority of over-long durations. Over-long
// durations (jumps past the cap, bogus declarations) never count as more
// media than is there. It reports how many reps it checked.
func checkRealMediaKept(in cutInput, real [][][]float64, plan cutPlan) (int, error) {
	if in.MaxAge <= 0 || in.Excess > 0 {
		return 0, nil
	}
	maxAge := in.MaxAge.Seconds()
	checked := 0
	var carry float64
	carryOK := true
	for p := len(in.Periods) - 1; p >= 0; p-- {
		per := in.Periods[p]
		for x, rep := range per.Reps {
			if !carryOK || overlongMajority(rep.Segs, real[p][x]) {
				continue
			}
			var kept, all float64
			for i := range rep.Segs {
				all += real[p][x][i]
				if i >= plan.Periods[p].Delete[x] {
					kept += real[p][x][i]
				}
			}
			if carry+kept < min(maxAge, carry+all) {
				return checked, fmt.Errorf("l: P%d rep %d keeps %v s of real media with carry %v, want at least min(%v, %v)",
					p, x, kept, carry, maxAge, carry+all)
			}
			checked++
		}
		if ref := propRef(per.Reps); ref >= 0 {
			if overlongMajority(per.Reps[ref].Segs, real[p][ref]) {
				carryOK = false
			}
			for _, d := range real[p][ref] {
				carry += d
			}
		}
	}
	return checked, nil
}

func cloneCutInput(in cutInput) cutInput {
	out := in
	out.Periods = slices.Clone(in.Periods)
	for p, per := range in.Periods {
		out.Periods[p].Reps = slices.Clone(per.Reps)
		for x, rep := range per.Reps {
			out.Periods[p].Reps[x] = cutRep{Kind: rep.Kind, Segs: slices.Clone(rep.Segs)}
		}
	}
	return out
}

// propRef is the reference rep, computed here and not by the code under
// test: the first video rep, else the first audio rep; an empty one is none.
func propRef(reps []cutRep) int {
	for _, k := range []cutKind{cutVideo, cutAudio} {
		for x, rep := range reps {
			if rep.Kind == k {
				if len(rep.Segs) == 0 {
					return -1
				}
				return x
			}
		}
	}
	return -1
}

// propDur is the media one segment counts for, computed here and not by
// the code under test: a timed segment's End-Start when it is at least 0
// and at most 4 times the lower median of its rep's positive timed
// durations, else 0; an untimed segment 0.
func propDur(segs []cutSeg, i int) float64 {
	s := segs[i]
	if !s.Timed {
		return 0
	}
	var pos []float64
	for _, o := range segs {
		if d := o.End - o.Start; o.Timed && d > 0 {
			pos = append(pos, d)
		}
	}
	if len(pos) == 0 {
		return 0
	}
	slices.Sort(pos)
	d := s.End - s.Start
	if d < 0 || d > 4*pos[(len(pos)-1)/2] {
		return 0
	}
	return d
}

// propCarry is each period's carry: the media of newer periods' references.
// Every duration is a multiple of 0.5 s here, so float sums are exact in any
// order.
func propCarry(in cutInput) []float64 {
	carry := make([]float64, len(in.Periods))
	var sum float64
	for p := len(in.Periods) - 1; p >= 0; p-- {
		carry[p] = sum
		if ref := propRef(in.Periods[p].Reps); ref >= 0 {
			sum += newerMedia(in.Periods[p].Reps[ref].Segs, -1)
		}
	}
	return carry
}

// newerMedia is the media of rep's segments after index i.
func newerMedia(segs []cutSeg, i int) float64 {
	var sum float64
	for k := i + 1; k < len(segs); k++ {
		sum += propDur(segs, k)
	}
	return sum
}

// refMonotone is whether every period's reference never rewinds; the
// property test counts how many inputs check monotonicity with one that
// does.
func refMonotone(in cutInput) bool {
	for _, per := range in.Periods {
		ref := propRef(per.Reps)
		if ref < 0 {
			continue
		}
		last := -1e300
		for _, s := range per.Reps[ref].Segs {
			if s.Timed {
				if s.End < last {
					return false
				}
				last = s.End
			}
		}
	}
	return true
}

func checkCutInvariants(in cutInput, plan cutPlan) error {
	maxAge, floor := in.MaxAge.Seconds(), in.Floor.Seconds()
	carry := propCarry(in)
	if len(plan.Periods) != len(in.Periods) {
		return fmt.Errorf("a: %d periods planned for %d", len(plan.Periods), len(in.Periods))
	}
	for p, per := range in.Periods {
		pc := plan.Periods[p]
		if len(pc.Delete) != len(per.Reps) {
			return fmt.Errorf("a: P%d: %d prefixes for %d reps", p, len(pc.Delete), len(per.Reps))
		}
		allGone := len(per.Reps) > 0
		for x, rep := range per.Reps {
			n := pc.Delete[x]
			if n < 0 || n > len(rep.Segs) {
				return fmt.Errorf("a: P%d rep %d: prefix %d of %d", p, x, n, len(rep.Segs))
			}
			if per.Listed && len(rep.Segs) > 0 && n > len(rep.Segs)-1 {
				return fmt.Errorf("a: P%d rep %d listed: prefix %d of %d", p, x, n, len(rep.Segs))
			}
			if n < len(rep.Segs) {
				allGone = false
			}
			// k: under the age rule alone, what a rep keeps, with its newer
			// periods' references, is at least MaxAge of media, or all of it:
			// a gap or a rewind never counts as more than its clamp.
			if maxAge > 0 && in.Excess == 0 {
				kept, all := carry[p]+newerMedia(rep.Segs, n-1), carry[p]+newerMedia(rep.Segs, -1)
				if kept < min(maxAge, all) {
					return fmt.Errorf("k: P%d rep %d keeps %v s of media with carry, want at least min(%v, %v)", p, x, kept, maxAge, all)
				}
			}
			if maxAge == 0 && in.Excess == 0 && n > 0 {
				return fmt.Errorf("b: P%d rep %d deletes %d with no limit", p, x, n)
			}
			for i, s := range rep.Segs[:n] {
				media := carry[p] + newerMedia(rep.Segs, i)
				if media < floor {
					return fmt.Errorf("c: P%d rep %d seg %d deleted inside the floor (%v < %v)", p, x, s.SegNo, media, floor)
				}
				age := in.Now.Sub(s.ModTime)
				if in.Excess == 0 {
					if s.Timed && media < maxAge {
						return fmt.Errorf("d: P%d rep %d seg %d deleted at %v s of media < MaxAge", p, x, s.SegNo, media)
					}
					if !s.Gone && (s.ModTime.IsZero() || age < in.MaxAge) {
						return fmt.Errorf("d: P%d rep %d seg %d deleted, modified %v ago", p, x, s.SegNo, age)
					}
				} else if !s.Gone && (s.ModTime.IsZero() || age < in.Floor) {
					return fmt.Errorf("e: P%d rep %d seg %d deleted, modified %v ago", p, x, s.SegNo, age)
				}
			}
		}
		if pc.Whole && (per.Listed || !allGone) {
			return fmt.Errorf("f: P%d whole (listed %v, every rep gone %v)", p, per.Listed, allGone)
		}
		if maxAge == 0 && in.Excess == 0 && pc.Whole {
			return fmt.Errorf("b: P%d whole with no limit", p)
		}
	}
	return nil
}

// unguarded is in with every file long modified and every period
// unlisted, so that no mtime guard and no keep-one stops the reference
// short of where the limits put it.
func unguarded(in cutInput) cutInput {
	out := cloneCutInput(in)
	for p := range out.Periods {
		out.Periods[p].Listed = false
		for x := range out.Periods[p].Reps {
			for i := range out.Periods[p].Reps[x].Segs {
				out.Periods[p].Reps[x].Segs[i].ModTime = cutOld
			}
		}
	}
	return out
}

// checkNoDeeperThanRef is invariant j: in a period whose reference keeps a
// timed segment, no other rep loses a timed segment whose depth (carry +
// summed duration of newer segments in its own rep) is below the depth of
// the reference's oldest kept timed segment. That is, no rep is cut deeper,
// in its own media time, than the reference. It holds exactly when nothing
// but the limits and the floor stops the reference (no mtime guard, no
// keep-one), as on unguarded inputs, rewinding reference or not.
func checkNoDeeperThanRef(in cutInput, plan cutPlan) error {
	carry := propCarry(in)
	for p, per := range in.Periods {
		ref := propRef(per.Reps)
		if ref < 0 {
			continue
		}
		refSegs := per.Reps[ref].Segs
		kept := -1
		for i := plan.Periods[p].Delete[ref]; i < len(refSegs); i++ {
			if refSegs[i].Timed {
				kept = i
				break
			}
		}
		if kept < 0 {
			continue
		}
		bound := carry[p] + newerMedia(refSegs, kept)
		for x, rep := range per.Reps {
			if x == ref {
				continue
			}
			for i, s := range rep.Segs[:plan.Periods[p].Delete[x]] {
				if d := carry[p] + newerMedia(rep.Segs, i); s.Timed && d < bound {
					return fmt.Errorf("j: P%d rep %d seg %d deleted at depth %v, below the reference's oldest kept (seg %d, depth %v)",
						p, x, s.SegNo, d, refSegs[kept].SegNo, bound)
				}
			}
		}
	}
	return nil
}

// checkReferenceNeverBlocked is invariant m, on an input with the age rule
// alone, old files and no listed period: each period's reference deletes at
// least through its last timed segment whose depth (carry + newer media,
// computed here) reaches both MaxAge and Floor.
func checkReferenceNeverBlocked(in cutInput, plan cutPlan) error {
	maxAge, floor := in.MaxAge.Seconds(), in.Floor.Seconds()
	carry := propCarry(in)
	for p, per := range in.Periods {
		ref := propRef(per.Reps)
		if ref < 0 {
			continue
		}
		segs := per.Reps[ref].Segs
		want := 0
		for i, s := range segs {
			if d := carry[p] + newerMedia(segs, i); s.Timed && d >= maxAge && d >= floor {
				want = i + 1
			}
		}
		if got := plan.Periods[p].Delete[ref]; got < want {
			return fmt.Errorf("m: P%d reference deletes %d, but its segments through %d are aged and floored", p, got, want)
		}
	}
	return nil
}

// deletes reports whether b deletes a segment that a keeps.
func deletesMore(a, b cutPlan) bool {
	for p := range a.Periods {
		for x := range a.Periods[p].Delete {
			if b.Periods[p].Delete[x] > a.Periods[p].Delete[x] {
				return true
			}
		}
	}
	return false
}

// withoutRep is in with rep x of period p removed.
func withoutRep(in cutInput, p, x int) cutInput {
	out := cloneCutInput(in)
	out.Periods[p].Reps = slices.Delete(out.Periods[p].Reps, x, x+1)
	return out
}

func allUntimed(rep cutRep) bool {
	for _, s := range rep.Segs {
		if s.Timed {
			return false
		}
	}
	return true
}

func TestPlanCutProperties(t *testing.T) {
	const inputs = 20000
	t.Logf("seed %d, %d inputs; replay one with rand.NewPCG(seed, i)", cutPropertySeed, inputs)
	start := time.Now()
	var rewindingG, deleting, wholes, over, checkedJ, checkedL int
	for i := range inputs {
		in, real := genCutInput(rand.New(rand.NewPCG(cutPropertySeed, uint64(i))))
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("input %d (seed %d): %s\ninput: %+v", i, cutPropertySeed, fmt.Sprintf(format, args...), in)
		}
		before := cloneCutInput(in)
		plan := planCut(in)
		if !reflect.DeepEqual(in, before) {
			fail("h: the input was mutated")
		}
		if again := planCut(in); !reflect.DeepEqual(plan, again) {
			fail("h: not deterministic: %+v then %+v", plan, again)
		}
		if err := checkCutInvariants(in, plan); err != nil {
			fail("%v\nplan: %+v", err, plan)
		}
		n, err := checkRealMediaKept(in, real, plan)
		if err != nil {
			fail("%v\nplan: %+v", err, plan)
		}
		checkedL += n
		bare := unguarded(in)
		if err := checkNoDeeperThanRef(bare, planCut(bare)); err != nil {
			fail("%v (on the input with every file old and every period unlisted)", err)
		}
		checkedJ++
		for _, pc := range plan.Periods {
			if slices.ContainsFunc(pc.Delete, func(n int) bool { return n > 0 }) {
				deleting++
				break
			}
		}
		for _, pc := range plan.Periods {
			if pc.Whole {
				wholes++
				break
			}
		}
		if plan.OverLimit {
			over++
		}

		// g: a higher MaxAge never deletes more, rewinding reference or not.
		if in.MaxAge > 0 {
			higher := cloneCutInput(in)
			higher.MaxAge += time.Duration(1+i%100) * sec
			if hp := planCut(higher); deletesMore(plan, hp) {
				fail("g: MaxAge %v -> %v deletes more\nplan: %+v\nhigher: %+v", in.MaxAge, higher.MaxAge, plan, hp)
			}
			if !refMonotone(in) {
				rewindingG++
			}
		}
		// m: the age rule alone, on old files in unlisted periods, deletes
		// every timed reference segment that is aged and floored: nothing
		// in the reference's own timestamps holds it back.
		if in.MaxAge > 0 {
			bare := unguarded(in)
			bare.Excess = 0
			if err := checkReferenceNeverBlocked(bare, planCut(bare)); err != nil {
				fail("%v", err)
			}
		}
		// g: Excess 0 never deletes more.
		if in.Excess > 0 {
			zero := cloneCutInput(in)
			zero.Excess = 0
			if zp := planCut(zero); deletesMore(plan, zp) {
				fail("g: Excess %d -> 0 deletes more\nplan: %+v\nzero: %+v", in.Excess, plan, zp)
			}
		}

		// i: a text, other or untimed non-reference rep changes nothing for
		// video and audio under the age rule; under the byte rule its bytes
		// can only spare them.
		for p, per := range in.Periods {
			ref := propRef(per.Reps)
			for x, rep := range per.Reps {
				// An untimed video or audio rep counts only when it is
				// not, and its removal does not make, the reference: an
				// empty first video, say, is "no reference" and removing
				// it promotes the audio.
				side := rep.Kind == cutText || rep.Kind == cutOther
				if !side && len(rep.Segs) > 0 && allUntimed(rep) && x != ref {
					after := propRef(slices.Delete(slices.Clone(per.Reps), x, x+1))
					side = after == ref || (ref > x && after == ref-1)
				}
				if !side {
					continue
				}
				wp := planCut(withoutRep(in, p, x))
				for q, qper := range in.Periods {
					for y, yrep := range qper.Reps {
						if yrep.Kind != cutVideo && yrep.Kind != cutAudio || (q == p && y == x) {
							continue
						}
						yy := y
						if q == p && y > x {
							yy--
						}
						got, want := wp.Periods[q].Delete[yy], plan.Periods[q].Delete[y]
						if in.Excess == 0 && got != want {
							fail("i: removing P%d rep %d moves P%d rep %d from %d to %d", p, x, q, y, want, got)
						}
						if in.Excess > 0 && got < want {
							fail("i: removing P%d rep %d makes P%d rep %d delete %d, not %d", p, x, q, y, got, want)
						}
					}
				}
			}
		}
	}
	t.Logf("%d inputs in %v: %d delete, %d have a whole period, %d over the limit; "+
		"%d with a rewinding reference checked for MaxAge monotonicity; j checked on %d; l checked on %d reps",
		inputs, time.Since(start).Round(time.Millisecond), deleting, wholes, over, rewindingG, checkedJ, checkedL)
}

// TestPlanCutRewindKeepsMaxAgeMonotonicity is the former counter-example
// for monotonicity in MaxAge: with a reference that rewinds, a lower MaxAge
// once put T after the rewind, where it stopped a rep that does not rewind
// (audio deleted 0 at 4 s and 5 at 30 s). T is now the largest aged End,
// before the rewind, so the lower limit deletes more, as it should.
func TestPlanCutRewindKeepsMaxAgeMonotonicity(t *testing.T) {
	mk := func(maxAge time.Duration) cutInput {
		return input(maxAge, 0, 0, period(true,
			mkRep(cutVideo, segRun(1, 10, 900000, 2), segRun(11, 10, 0, 2)),
			mkRep(cutAudio, segRun(1, 20, 900000, 2))))
	}
	low, high := planCut(mk(4*sec)), planCut(mk(30*sec))
	if got := [2]int{low.Periods[0].Delete[1], high.Periods[0].Delete[1]}; got != [2]int{10, 5} {
		t.Fatalf("audio deletes %v at MaxAge 4 s and 30 s, want [10 5]", got)
	}
}

// segDurations believes a timed duration in [0, 4 x the lower median of the
// rep's positive durations] and counts any other as 0, for reps of one and
// two segments, equal durations and genuinely variable ones.
func TestSegDurations(t *testing.T) {
	timed := func(durs ...float64) []cutSeg {
		var segs []cutSeg
		clock := 0.0
		for k, d := range durs {
			segs = append(segs, cutSeg{SegNo: uint64(k), Timed: true, Start: clock, End: clock + d})
			clock += max(d, 0)
		}
		return segs
	}
	for _, row := range []struct {
		name string
		segs []cutSeg
		want []float64
	}{
		{"one segment", timed(6), []float64{6}},
		{"two segments, one a 10 h gap: not believed", timed(36000, 2), []float64{0, 2}},
		{"two segments, one a rewind", timed(-900000, 2), []float64{0, 2}},
		{"all equal", timed(2, 2, 2, 2), []float64{2, 2, 2, 2}},
		{"HLS 2-12 s, kept whole", timed(2, 12, 6, 4, 10, 8, 3, 12), []float64{2, 12, 6, 4, 10, 8, 3, 12}},
		{"mostly 2 s with one 12 s: the 12 s counts 0 (keeps more)", timed(2, 2, 2, 12, 2), []float64{2, 2, 2, 0, 2}},
		{"exactly the cap is believed", timed(2, 8, 2), []float64{2, 8, 2}},
		{"nothing positive counts nothing", timed(0, -5), []float64{0, 0}},
		{"untimed counts nothing", append(timed(2, 2), cutSeg{SegNo: 9}), []float64{2, 2, 0}},
	} {
		if got := segDurations(row.segs); !slices.Equal(got, row.want) {
			t.Errorf("%s: %v, want %v", row.name, got, row.want)
		}
	}
}

// HeldBack counts the timed segments only the time condition keeps: a rep
// ahead of the reference holds its aged segments back; one behind, a
// well-behaved one, one inside the mtime guard and one with nothing aged
// hold none back.
func TestPlanCutHeldBack(t *testing.T) {
	ahead := segRun(0, 300, 36000, 2)
	for _, row := range []struct {
		name string
		in   cutInput
		held [][]int
	}{
		{"audio 10 h ahead holds back its 200 aged segments",
			input(200*sec, 60*sec, 0, period(true, mkRep(cutVideo, plain300()), mkRep(cutAudio, ahead))),
			[][]int{{0, 200}}},
		{"audio 3 h behind holds back nothing",
			input(200*sec, 60*sec, 0, period(true, mkRep(cutVideo, segRun(0, 300, 10800, 2)), mkRep(cutAudio, segRun(0, 300, 0, 2)))),
			[][]int{{0, 0}}},
		{"well-behaved holds back nothing",
			input(200*sec, 60*sec, 0, period(true, mkRep(cutVideo, plain300()), mkRep(cutAudio, plain300()))),
			[][]int{{0, 0}}},
		{"ahead, but inside the mtime guard, holds back nothing",
			input(200*sec, 60*sec, 0, period(true, mkRep(cutVideo, plain300()),
				mkRep(cutAudio, modifiedAll(segRun(0, 300, 36000, 2), 100*sec)))),
			[][]int{{0, 0}}},
		{"ahead, nothing aged, holds back nothing",
			input(1000*sec, 60*sec, 0, period(true, mkRep(cutVideo, plain300()), mkRep(cutAudio, segRun(0, 300, 36000, 2)))),
			[][]int{{0, 0}}},
		{"ahead, a young file at 50: only 0..49 are held back",
			input(200*sec, 60*sec, 0, period(true, mkRep(cutVideo, plain300()),
				mkRep(cutAudio, edit(segRun(0, 300, 36000, 2), 50, modifiedAgo(10*sec))))),
			[][]int{{0, 50}}},
		{"a period its newer periods age whole has T = +Inf: the ahead rep goes, its kept newest is not held back",
			input(10*sec, 0, 0,
				period(true, mkRep(cutVideo, segRun(0, 5, 0, 2)), mkRep(cutAudio, segRun(0, 5, 36000, 2))),
				period(true, mkRep(cutVideo, segRun(0, 50, 100, 2)))),
			[][]int{{0, 0}, {0}}},
		{"no age rule, no count",
			input(0, 60*sec, 1000, period(true, mkRep(cutVideo, plain300()), mkRep(cutAudio, ahead))),
			[][]int{{0, 0}}},
	} {
		plan := planCut(row.in)
		var got [][]int
		for _, pc := range plan.Periods {
			got = append(got, pc.HeldBack)
		}
		if !reflect.DeepEqual(got, row.held) {
			t.Errorf("%s: HeldBack %v, want %v", row.name, got, row.held)
		}
	}
}

func plain300() []cutSeg { return segRun(0, 300, 0, 2) }

// modifiedAll sets every segment's ModTime to d before cutNow.
func modifiedAll(segs []cutSeg, d time.Duration) []cutSeg {
	for i := range segs {
		segs[i].ModTime = cutNow.Add(-d)
	}
	return segs
}
