package dashingest

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/store"
)

// Description is a DASH channel's DASH description (CONTEXT.md): its origin
// MPD with each Period renamed to the gateway period its segments go to
// (ADR-0007). While the channel ingests it is the origin's current MPD; once
// the channel is VOD, VOD describes every period the gateway stored, each from
// the origin MPD that listed it (ADR-0008).
//
// The MPDs it returns are never modified afterwards: every Accept returns a
// new one, which shares the AdaptationSets and representations of the origin
// MPD it was given.
type Description struct {
	dataDir   string
	channelID string
	ci        *index.ChannelIndex

	mu sync.Mutex
	// generations maps an origin period ID to the restart generation of the
	// gateway period its segments currently go to (ADR-0007).
	generations map[string]int
	// lastAST is the availabilityStartTime of the last dynamic MPD accepted.
	lastAST time.Time
	// saved maps each gateway period whose origin MPD has been saved to the
	// representations that copy lists (periodContents), so a period's copy is
	// rewritten only when the origin changes what it carries.
	saved map[string]string
	live  *imdp.ParsedMPD
	raw   []byte
	// liveAt is the instant live was planned at (LiveAt).
	liveAt time.Time
}

// NewDescription returns the empty description of channel channelID, whose
// stored periods ci indexes and whose period copies go under dataDir.
func NewDescription(dataDir, channelID string, ci *index.ChannelIndex) *Description {
	return &Description{
		dataDir:     dataDir,
		channelID:   channelID,
		ci:          ci,
		generations: make(map[string]int),
		saved:       make(map[string]string),
	}
}

// RestoreDescription reads back the origin MPD Persist saved for channel
// channelID, as the description of a VOD restart. Its periods are named as
// the latest generation ci holds of each, never as a new restart, and nothing
// is written. An error means the channel has nothing to describe its stored
// media from.
func RestoreDescription(dataDir, channelID string, ci *index.ChannelIndex) (*Description, error) {
	raw, err := os.ReadFile(store.ChannelOriginMPDPath(dataDir, channelID))
	if err != nil {
		return nil, fmt.Errorf("origin MPD unavailable: %w", err)
	}
	p, err := imdp.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("origin MPD %s unreadable: %w", store.OriginMPDFileName, err)
	}
	// Without the instant, a dynamic MPD cannot say what it listed; a
	// static one needs none.
	var at time.Time
	if text, err := os.ReadFile(store.ChannelOriginMPDTimePath(dataDir, channelID)); err == nil {
		at, _ = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(text)))
	}
	d := NewDescription(dataDir, channelID, ci)
	d.mu.Lock()
	d.live = d.rename(p, nil, time.Time{})
	d.raw = raw
	d.liveAt = at
	d.mu.Unlock()
	return d, nil
}

// Accept takes p, parsed from raw, as the origin's current MPD and returns it
// renamed to the gateway periods its segments go to, starting a new one for
// each period the origin has restarted (ADR-0007). held reports the highest
// segment number the gateway holds or has queued for a representation
// (queue.RepKey); a nil held never starts one. now places a dynamic MPD's
// live window.
//
// p is not modified. Accept then saves raw as the origin MPD of each period it
// sees for the first time, or whose AdaptationSets and representations
// changed (ADR-0008). raw is kept as it is, for Persist.
func (d *Description) Accept(raw []byte, p *imdp.ParsedMPD, held func(repKey string) uint64, now time.Time) *imdp.ParsedMPD {
	d.mu.Lock()
	out := d.rename(p, held, now)
	d.live, d.raw, d.liveAt = out, raw, now
	toSave := d.periodsToSave(out)
	d.mu.Unlock()
	d.savePeriodMPDs(toSave, raw)
	return out
}

// Live returns the MPD the last Accept returned, or the restored one; nil
// before either.
func (d *Description) Live() *imdp.ParsedMPD {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.live
}

// LiveAt is the instant Live was planned at: the now its Accept was given,
// or what Persist saved of it for a restored one. A dynamic Live lists, at
// that instant, what the channel ingested from it. It is zero before an
// Accept, and for a restored description whose instant was not saved.
func (d *Description) LiveAt() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.liveAt
}

// Persist saves the origin MPD Live was parsed from, and the instant it was
// planned at, where RestoreDescription reads them back.
func (d *Description) Persist() error {
	d.mu.Lock()
	raw, at := d.raw, d.liveAt
	d.mu.Unlock()
	if len(raw) == 0 {
		return errors.New("no origin MPD")
	}
	if err := store.WriteDurable(store.ChannelOriginMPDPath(d.dataDir, d.channelID), raw, 0o644); err != nil {
		return err
	}
	if at.IsZero() {
		return nil
	}
	return store.WriteDurable(store.ChannelOriginMPDTimePath(d.dataDir, d.channelID), []byte(at.UTC().Format(time.RFC3339Nano)+"\n"), 0o644)
}

// VOD returns the MPD a VOD channel's DASH manifests are generated from: Live,
// the last MPD the origin served, with every period snap holds that Live no
// longer lists put back in timeline order, and warnings naming the periods it
// had to leave out (ADR-0008).
//
// Live lists only what the origin still offered at the end. A period that
// rolled off it, or the gateway period an origin restart ended (ADR-0007), is
// still on disk and in the VOD index, and without a description of its
// AdaptationSets and representations no DASH manifest can name its segments.
// Each such period is described by the origin MPD saved in its directory
// while it was listed. A period stored before those copies existed borrows
// the description of the period in Live that has the same origin Period ID,
// which holds for a restarted stream; one with neither is left out and
// reported as a warning, as ADR-0004 has the VOD complete regardless.
//
// It only reads files. The result may be Live itself; neither is modified.
// A nil Live yields nil.
func (d *Description) VOD(snap index.Snapshot) (*imdp.ParsedMPD, []string) {
	final := d.Live()
	if final == nil {
		return nil, nil
	}
	byID := make(map[string]*imdp.ParsedPeriod, len(final.Periods))
	docOrder := make([]string, 0, len(final.Periods))
	for _, p := range final.Periods {
		byID[p.ID] = p
		docOrder = append(docOrder, p.ID)
	}
	var warnings []string
	for _, id := range snap.PeriodIDs(docOrder) {
		if _, listed := byID[id]; listed {
			continue
		}
		p, err := savedOriginPeriod(d.dataDir, d.channelID, id)
		if p == nil {
			p = renamedPeriod(sameOriginPeriod(final, id), id)
		}
		if p == nil {
			if err == nil {
				err = errors.New("no saved origin MPD")
			}
			warnings = append(warnings, fmt.Sprintf("period %s left out of the DASH manifests: %v", id, err))
			continue
		}
		byID[id] = p
	}
	if len(byID) == len(final.Periods) {
		return final, warnings
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	out := *final
	out.Periods = make([]*imdp.ParsedPeriod, 0, len(ids))
	for _, id := range index.OrderPeriodIDs(ids, docOrder) {
		out.Periods = append(out.Periods, byID[id])
	}
	return &out, warnings
}

// rename returns a copy of p whose periods are named as the gateway periods
// their segments go to.
//
// A gateway period's identity is the origin's Period ID only until the origin
// restarts its numbering inside that Period. Left under the same ID, the
// restarted stream's segments land in the period that holds the old ones:
// lower numbers are taken for holes and backfilled into it, higher ones are
// appended after it with timestamps that run backwards, and its playlists
// splice the two streams together.
//
// A dynamic origin period has restarted when any of its representations
// lists a highest segment number below the one held reports for it — a live
// edge never moves backwards — or when the MPD's availabilityStartTime
// changed since the last dynamic MPD accepted. The second catches a restart
// that kept its numbering, but only while the gateway runs: the previous
// value is not persisted.
//
// Caller holds d.mu.
func (d *Description) rename(p *imdp.ParsedMPD, held func(string) uint64, now time.Time) *imdp.ParsedMPD {
	dynamic := p.Type == imdp.PresentationDynamic
	astChanged := dynamic && !d.lastAST.IsZero() && !p.AvailabilityStartTime.Equal(d.lastAST)
	if dynamic {
		d.lastAST = p.AvailabilityStartTime
	}
	out := *p
	out.Periods = make([]*imdp.ParsedPeriod, len(p.Periods))
	for i, period := range p.Periods {
		origin := period.ID
		gen := d.generation(origin)
		id := index.RestartPeriodID(origin, gen)
		if dynamic && held != nil && d.restarted(p, period, id, held, astChanged, now) {
			gen++
			d.generations[origin] = gen
			id = index.RestartPeriodID(origin, gen)
			slog.Info("origin restarted its numbering; starting a new period",
				"channel", d.channelID, "origin_period", origin, "period", id)
		}
		out.Periods[i] = renamedPeriod(period, id)
	}
	return &out
}

// generation returns the restart generation origin's segments currently go
// to. The first time an origin period is seen it is the latest generation the
// index already holds, so a gateway restart resumes the period it left off in
// rather than writing a restarted stream back into the old one.
//
// Caller holds d.mu.
func (d *Description) generation(origin string) int {
	if gen, ok := d.generations[origin]; ok {
		return gen
	}
	gen := 0
	if d.ci != nil {
		for _, id := range d.ci.PeriodIDs() {
			if g, ok := index.RestartGeneration(id, origin); ok && g > gen {
				gen = g
			}
		}
	}
	d.generations[origin] = gen
	return gen
}

// restarted reports whether the origin has restarted period of p since the
// gateway started gateway period periodID for it: held reports segments
// there, and either the MPD's availabilityStartTime changed or a
// representation lists a highest segment number at now below the one held
// reports for it.
func (d *Description) restarted(p *imdp.ParsedMPD, period *imdp.ParsedPeriod, periodID string, held func(string) uint64, astChanged bool, now time.Time) bool {
	holds, movedBack := false, false
	for _, as := range period.AdaptationSets {
		for _, rep := range as.Representations {
			h := held(repKey(d.channelID, periodID, as.ID, rep.ID))
			if h == 0 {
				continue
			}
			holds = true
			if listed, ok := p.Addressing("", period, as, rep).HighestListed(now); ok && listed < h {
				movedBack = true
			}
		}
	}
	return holds && (astChanged || movedBack)
}

// periodsToSave returns the gateway periods of p whose saved origin MPD is
// missing or lists other representations than p does, and records p's as
// saved.
//
// Caller holds d.mu.
func (d *Description) periodsToSave(p *imdp.ParsedMPD) map[string]string {
	var out map[string]string
	for _, period := range p.Periods {
		contents := periodContents(period)
		if d.saved[period.ID] == contents {
			continue
		}
		d.saved[period.ID] = contents
		if out == nil {
			out = make(map[string]string)
		}
		out[period.ID] = contents
	}
	return out
}

// periodContents names the AdaptationSets and representations a period lists.
func periodContents(period *imdp.ParsedPeriod) string {
	var b strings.Builder
	for _, as := range period.AdaptationSets {
		b.WriteString(as.ID)
		for _, rep := range as.Representations {
			b.WriteString("/" + rep.ID)
		}
		b.WriteString(";")
	}
	return b.String()
}

// savePeriodMPDs writes raw, the origin MPD that lists periods, into each
// period's directory. VOD reads the copy back to describe a period the
// origin's last MPD no longer lists: one that rolled off it, or the gateway
// period an origin restart ended (ADR-0008).
//
// A failed write is logged and retried on the next MPD; the copy is a
// fallback for the VOD manifests, not something ingest depends on.
func (d *Description) savePeriodMPDs(periods map[string]string, raw []byte) {
	if len(periods) == 0 || len(raw) == 0 || d.dataDir == "" {
		return
	}
	for id, contents := range periods {
		path := store.PeriodOriginMPDPath(d.dataDir, d.channelID, id)
		if err := store.Write(path, raw); err != nil {
			slog.Warn("save period origin MPD failed", "channel", d.channelID, "period", id, "err", err)
			d.mu.Lock()
			if d.saved[id] == contents {
				delete(d.saved, id)
			}
			d.mu.Unlock()
		}
	}
}

// savedOriginPeriod reads gateway period id from the origin MPD saved in its
// directory. A missing copy is not an error.
func savedOriginPeriod(dataDir, channelID, id string) (*imdp.ParsedPeriod, error) {
	raw, err := os.ReadFile(store.PeriodOriginMPDPath(dataDir, channelID, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	saved, err := imdp.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("saved origin MPD: %w", err)
	}
	origin := index.OriginPeriodID(id)
	for _, p := range saved.Periods {
		if p.ID == origin {
			return renamedPeriod(p, id), nil
		}
	}
	return nil, fmt.Errorf("saved origin MPD does not list period %s", origin)
}

// sameOriginPeriod returns the period of final that gateway period id shares
// its origin Period ID with, or nil.
func sameOriginPeriod(final *imdp.ParsedMPD, id string) *imdp.ParsedPeriod {
	origin := index.OriginPeriodID(id)
	for _, p := range final.Periods {
		if index.OriginPeriodID(p.ID) == origin {
			return p
		}
	}
	return nil
}

// renamedPeriod returns a copy of p named id, or nil for a nil p.
func renamedPeriod(p *imdp.ParsedPeriod, id string) *imdp.ParsedPeriod {
	if p == nil {
		return nil
	}
	cp := *p
	cp.ID = id
	return &cp
}
