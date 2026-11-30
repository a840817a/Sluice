// Package dashdecrypt decides which AdaptationSets of a DASH channel in key
// mode decrypt are decrypted during ingest, and remembers the decision
// (ADR-0010).
//
// The unit is one AdaptationSet of one period. It is decrypted only when the
// channel holds a key for the KID in the tenc box of every one of its
// representations' init segments, and for every KID their seig sample groups
// name, and the scheme is one internal/cenc decrypts; otherwise every
// representation of it stays ciphertext, as a passthrough channel stores it,
// and the reason is reported as a Warning.
//
// The decision is stored in the AdaptationSet's directory as decrypt.json,
// which holds each encrypted representation's cenc.TrackProtection, the
// representations that joined later and were refused with the KIDs they
// lacked, the KIDs whose segments were withheld, and never a key. The file
// exists exactly when the AdaptationSet is decrypted: it is written before the
// first clear init, or, for an AdaptationSet first stored as ciphertext,
// swapped in with the files convertAS rewrote once its keys arrived. It is read
// back when the channel starts.
//
// Content keys never appear in a log line, a warning or an error.
package dashdecrypt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// StateFileName is the file in an AdaptationSet directory that records it as
// decrypted.
const StateFileName = "decrypt.json"

// ASKey names one AdaptationSet of a channel: the gateway period ID
// (ADR-0007) and the AdaptationSet ID the parser gives it, which is its
// position in the period. Tasks, the index, the stored layout and the
// gateway's parsed MPD all use these IDs.
type ASKey struct {
	PeriodID string
	ASID     string
}

// asState is the content of decrypt.json.
type asState struct {
	// Reps holds the protection of each encrypted representation. A clear
	// representation of a decrypted AdaptationSet has no entry.
	Reps map[string]cenc.TrackProtection `json:"reps"`
	// URLVersion is set when a conversion rewrote files players could have
	// cached as ciphertext (Registry.URLVersion), and 0 for an AdaptationSet
	// decrypted from its first file.
	URLVersion uint64 `json:"url_version,omitempty"`
	// Refused lists the representations that joined the AdaptationSet after
	// its decision and could not be decrypted, so their init was refused
	// (addRep). They are not served until a later init of theirs is
	// accepted.
	Refused []string `json:"refused,omitempty"`
	// RefusedKIDs holds, per refused representation, the KIDs it was refused
	// for want of: empty for one refused for another reason, such as its
	// scheme.
	RefusedKIDs map[string][]cenc.KID `json:"refused_kids,omitempty"`
	// Withheld lists, per representation, the KIDs its segments rotated to
	// with no key held, so those segments were dropped unstored
	// (DecryptSegment). A KID leaves it once its key is held and a VOD
	// holds every segment it lists of the representation (Refetched); while
	// its key is held it is no warning, only what to fetch again. It is
	// kept on disk so a restart still reports the missing_key warning and
	// knows what to retry when the key arrives.
	Withheld map[string][]cenc.KID `json:"withheld,omitempty"`
}

// FetchInit fetches the init segment ref locates from the origin.
type FetchInit func(ctx context.Context, ref queue.InitRef) ([]byte, error)

// Registry is one channel's decryption state. It is safe for concurrent use.
type Registry struct {
	dataDir, channelID string
	// generation changes whenever an AdaptationSet becomes decrypted or a
	// representation is refused or accepted (isRefused), so a view derived
	// from them can be cached against it.
	generation atomic.Uint64
	// served caches Serve, keyed by the MPD it was given and generation.
	served atomic.Pointer[servedView]
	// keyEpoch counts the AddKeys calls.
	keyEpoch atomic.Uint64

	mu   sync.RWMutex
	keys cenc.KeySet
	// decrypted holds the AdaptationSets with a decrypt.json.
	decrypted map[ASKey]asState
	// kept holds the AdaptationSets this run decided to store as the origin
	// produced them, each with the KIDs its inits need. It closes the window
	// between that decision and the first stored file, which the on-disk
	// check cannot see.
	kept map[ASKey][]cenc.KID
	// lacked holds, per AdaptationSet stored as ciphertext, the KIDs whose
	// missing keys failed its latest conversion.
	lacked map[ASKey][]cenc.KID
	// notes holds one warning per AdaptationSet and kind, of the kinds that
	// report an event: missing_key is derived from the state (Warnings).
	notes map[warningKey]Warning
	// seen is every KID an init of this channel has carried.
	seen map[cenc.KID]bool
	// failed holds the AdaptationSets whose conversion failed, which
	// convertible leaves out, with the KIDs whose missing keys failed it.
	// AddKeys ends an entry when it adds a key for one of those KIDs, or
	// adds any key for an entry that lists none.
	failed map[ASKey][]cenc.KID
	// asDirs holds the directory of each AdaptationSet whose decrypt.json
	// lists a withheld or refused representation, for Refetched.
	asDirs map[ASKey]string
	// wake holds a pending wake-up of the converter (nudge).
	wake chan struct{}
	// wakeOnStore holds the representations whose init prepareInit found
	// may complete a conversion; initStored wakes the converter once it is
	// written.
	wakeOnStore map[repKey]bool

	locksMu sync.Mutex
	locks   map[ASKey]*sync.Mutex
	// initLocks keep a conversion's swap from overlapping the storing of an
	// init of the same AdaptationSet (holdInit).
	initLocks map[ASKey]*sync.RWMutex
}

// repKey names one representation of an AdaptationSet.
type repKey struct {
	as    ASKey
	repID string
}

type warningKey struct {
	as   ASKey
	kind string
}

// newRegistry returns the registry of channelID, whose media lives under
// dataDir, decrypting with keys. It knows no decision until load.
func newRegistry(dataDir, channelID string, keys cenc.KeySet) *Registry {
	r := &Registry{
		dataDir:     dataDir,
		channelID:   channelID,
		keys:        make(cenc.KeySet, len(keys)),
		decrypted:   make(map[ASKey]asState),
		kept:        make(map[ASKey][]cenc.KID),
		lacked:      make(map[ASKey][]cenc.KID),
		notes:       make(map[warningKey]Warning),
		seen:        make(map[cenc.KID]bool),
		failed:      make(map[ASKey][]cenc.KID),
		asDirs:      make(map[ASKey]string),
		wake:        make(chan struct{}, 1),
		wakeOnStore: make(map[repKey]bool),
		locks:       make(map[ASKey]*sync.Mutex),
		initLocks:   make(map[ASKey]*sync.RWMutex),
	}
	for kid, k := range keys {
		r.keys[kid] = k
	}
	return r
}

// Open returns the registry of channelID, whose media lives under dataDir,
// decrypting with keys, once it has finished or undone the conversions a
// crash interrupted (recoverStaging) and read the decisions stored on disk
// (load). It runs before anything reads or writes the channel's stored
// media. Only a failed recovery is returned: the channel cannot run until an
// operator resolves it. A decision that cannot be read is logged.
func Open(dataDir, channelID string, keys cenc.KeySet) (*Registry, error) {
	if err := recoverStaging(store.ChannelDir(dataDir, channelID)); err != nil {
		return nil, err
	}
	r := newRegistry(dataDir, channelID, keys)
	if err := r.load(); err != nil {
		slog.Warn("decrypt state could not be read", "channel", channelID, "err", err)
	}
	return r, nil
}

// AddKeys gives the registry more keys. AdaptationSets decided from now on
// can use them, and one already stored as ciphertext can be converted
// (convertible), including one whose conversion failed before for want of
// one of them, or for a reason no KID names; the converter is woken. A KID
// they cover leaves the missing_key warnings at once, though the segments
// withheld for it are stored only when fetched again.
//
// reoffer, when not nil, is called with the queue.RepKey of each
// representation worth fetching again now that these keys are held, unless
// there is none: those whose init was refused, or whose segments were
// withheld for want of one of the keys. A representation refused for another
// reason, such as its scheme, is not listed. The key epoch has advanced by
// then, so the next init preparation of each tries again, and the registry
// lock is not held, so reoffer may call back into the registry.
func (r *Registry) AddKeys(keys []cenc.Key, reoffer func(repKeys []string)) {
	added := make([]cenc.KID, len(keys))
	for i, k := range keys {
		added[i] = k.KID
	}
	r.mu.Lock()
	for _, k := range keys {
		r.keys[k.KID] = k.Value
	}
	for as, missing := range r.failed {
		if len(missing) == 0 || intersects(missing, added) {
			delete(r.failed, as)
		}
	}
	retriable := r.retriable(added)
	r.mu.Unlock()
	r.keyEpoch.Add(1)
	r.nudge()
	if reoffer == nil || len(retriable) == 0 {
		return
	}
	reoffer(r.repKeys(retriable))
}

// Retriable lists, as queue.RepKey, the representations worth fetching
// again with the keys the registry holds: those AddKeys would offer had
// each held key just been added. Keys added while the channel was stopped
// are found this way when it starts again, as are those whose fetch into a
// VOD has not yet stored everything (Refetched).
func (r *Registry) Retriable() []string {
	r.mu.RLock()
	held := make([]cenc.KID, 0, len(r.keys))
	for kid := range r.keys {
		held = append(held, kid)
	}
	retriable := r.retriable(held)
	r.mu.RUnlock()
	return r.repKeys(retriable)
}

// Refetched reports that every segment a VOD lists for the representations
// repKeys name is now stored. The KIDs they were withheld or refused for
// whose keys are held leave their state and decrypt.json, so Retriable
// lists them no more; a KID still without a key stays. Until then a
// representation keeps them, whatever of it was stored, so the next start
// tries again. A failure to write is logged: that start only tries again.
func (r *Registry) Refetched(repKeys []string) {
	want := make(map[string]bool, len(repKeys))
	for _, k := range repKeys {
		want[k] = true
	}
	var ases []ASKey
	r.mu.RLock()
	for as, st := range r.decrypted {
		for _, m := range []map[string][]cenc.KID{st.Withheld, st.RefusedKIDs} {
			for id := range m {
				if want[queue.RepKey(r.channelID, as.PeriodID, as.ASID, id)] && !slices.Contains(ases, as) {
					ases = append(ases, as)
				}
			}
		}
	}
	r.mu.RUnlock()
	for _, as := range ases {
		r.settle(as, want)
	}
}

// settle drops from as's withheld and refused KIDs of the representations
// want names those whose keys are held, and writes decrypt.json if that
// changed anything.
func (r *Registry) settle(as ASKey, want map[string]bool) {
	// Every writer of a decrypted AdaptationSet's decrypt.json holds its
	// lock, so the state read under it stays current until written.
	defer r.asLock(as)()
	r.mu.RLock()
	st, ok := r.decrypted[as]
	dir := r.asDirs[as]
	changed := false
	var next asState
	if ok && dir != "" {
		next = st.clone()
		for _, m := range []map[string][]cenc.KID{next.Withheld, next.RefusedKIDs} {
			for id, kids := range m {
				if !want[queue.RepKey(r.channelID, as.PeriodID, as.ASID, id)] {
					continue
				}
				n := len(kids)
				left := slices.DeleteFunc(kids, func(k cenc.KID) bool { _, held := r.keys[k]; return held })
				if len(left) == n {
					continue
				}
				changed = true
				if len(left) == 0 {
					delete(m, id)
				} else {
					m[id] = left
				}
			}
		}
	}
	r.mu.RUnlock()
	if !changed {
		return
	}
	if err := writeState(dir, next); err != nil {
		slog.Warn("withheld segments fetched but still recorded on disk", "channel", r.channelID,
			"period", as.PeriodID, "as", as.ASID, "err", err)
		return
	}
	r.mu.Lock()
	r.decrypted[as] = next
	r.mu.Unlock()
}

// noteDir records dir as the directory of as (asDirs).
func (r *Registry) noteDir(as ASKey, dir string) {
	r.mu.Lock()
	r.asDirs[as] = dir
	r.mu.Unlock()
}

// repKeys names reps as queue.RepKey does.
func (r *Registry) repKeys(reps []refusedRep) []string {
	out := make([]string, len(reps))
	for i, rep := range reps {
		out[i] = queue.RepKey(r.channelID, rep.AS.PeriodID, rep.AS.ASID, rep.RepID)
	}
	return out
}

// intersects reports whether any KID of kids is in set.
func intersects(kids, set []cenc.KID) bool {
	return slices.ContainsFunc(kids, func(k cenc.KID) bool { return slices.Contains(set, k) })
}

// KeyEpoch changes each time keys are added. An init whose preparation
// started under an earlier epoch may have failed for want of a key it can
// now use.
func (r *Registry) KeyEpoch() uint64 { return r.keyEpoch.Load() }

// isRefused reports whether representation repID of the decrypted
// AdaptationSet as had its init refused and none accepted since: it
// joined after the AdaptationSet was decided, with a KID the channel holds
// no key for or a scheme it cannot decrypt, so nothing of it is stored.
func (r *Registry) isRefused(as ASKey, repID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Contains(r.decrypted[as].Refused, repID)
}

// refusedRep names one representation of an AdaptationSet.
type refusedRep struct {
	AS    ASKey
	RepID string
}

// retriable lists the representations of decrypted AdaptationSets worth
// fetching again now that the keys of added are held: those whose init was
// refused (isRefused) or whose segments were withheld for want of one of
// them. A representation refused for another reason, such as its scheme,
// is not listed. The caller holds r.mu.
func (r *Registry) retriable(added []cenc.KID) []refusedRep {
	var out []refusedRep
	for as, st := range r.decrypted {
		for _, id := range st.Refused {
			if intersects(st.RefusedKIDs[id], added) {
				out = append(out, refusedRep{AS: as, RepID: id})
			}
		}
		for id, kids := range st.Withheld {
			rep := refusedRep{AS: as, RepID: id}
			if intersects(kids, added) && !slices.Contains(out, rep) {
				out = append(out, rep)
			}
		}
	}
	return out
}

// isDecrypted reports whether the AdaptationSet as is decrypted.
func (r *Registry) isDecrypted(as ASKey) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.decrypted[as]
	return ok
}

// Key is the registry's cenc.KeyLookup.
func (r *Registry) Key(kid cenc.KID) ([16]byte, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.keys[kid]
	return k, ok
}

// asLock serializes the decisions about as. It returns the unlock function.
func (r *Registry) asLock(as ASKey) func() {
	r.locksMu.Lock()
	l := r.locks[as]
	if l == nil {
		l = new(sync.Mutex)
		r.locks[as] = l
	}
	r.locksMu.Unlock()
	l.Lock()
	return l.Unlock
}

// holdInit keeps a conversion of as from swapping its directory until the
// returned function is called. Whoever stores an init of as holds it from
// prepareInit until the init is written, so the init lands in the directory
// the decision was made for.
func (r *Registry) holdInit(as ASKey) func() {
	l := r.initLock(as)
	l.RLock()
	return l.RUnlock
}

// excludeInits waits for every holdInit of as to end and holds off new ones
// until the returned function is called.
func (r *Registry) excludeInits(as ASKey) func() {
	l := r.initLock(as)
	l.Lock()
	return l.Unlock
}

func (r *Registry) initLock(as ASKey) *sync.RWMutex {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	l := r.initLocks[as]
	if l == nil {
		l = new(sync.RWMutex)
		r.initLocks[as] = l
	}
	return l
}

// load reads the decision of every AdaptationSet stored on disk: a
// decrypt.json makes it decrypted, and the inits of its representations are
// cleared again, which repairs a crash between writing the file and the
// clear init. An AdaptationSet without one keeps what it stores, and an
// encrypted one is reported as a warning.
//
// Only a failure to list the channel's directories is returned; a damaged
// AdaptationSet is logged and reported as a warning.
func (r *Registry) load() error {
	periods, err := store.ScanChannel(r.dataDir, r.channelID)
	if err != nil {
		return err
	}
	for _, p := range periods {
		for _, as := range p.AdaptationSets {
			if len(as.Reps) == 0 {
				continue
			}
			r.loadAS(ASKey{PeriodID: p.ID, ASID: as.ID}, as)
		}
	}
	r.generation.Add(1)
	return nil
}

func (r *Registry) loadAS(key ASKey, as store.ASDir) {
	statePath := filepath.Join(as.Reps[0].ASDir(), StateFileName)
	raw, err := os.ReadFile(statePath)
	if err == nil {
		var st asState
		if err := json.Unmarshal(raw, &st); err != nil {
			slog.Error("decrypt state unreadable; the AdaptationSet is kept as stored",
				"channel", r.channelID, "period", key.PeriodID, "as", key.ASID, "err", err)
			r.record(key, Warning{Kind: KindMalformed, Message: fmt.Sprintf("%s unreadable: %v", StateFileName, err)})
			return
		}
		if st.Reps == nil {
			st.Reps = make(map[string]cenc.TrackProtection)
		}
		r.mu.Lock()
		// A KID whose key arrived while the channel was stopped stays: this
		// run's ingest offers the withheld segments again, as for any
		// segment not stored, and a VOD fetches them (Retriable) until
		// Refetched says it holds them all. Warnings leave it out.
		for _, kids := range st.Withheld {
			r.markSeen(kids)
		}
		r.decrypted[key] = st
		r.asDirs[key] = as.Reps[0].ASDir()
		for _, tp := range st.Reps {
			r.markSeen(tp.KIDs())
		}
		for _, kids := range st.RefusedKIDs {
			r.markSeen(kids)
		}
		r.mu.Unlock()
		for _, rep := range as.Reps {
			if _, ok := st.Reps[rep.RepID]; ok {
				r.reclearInit(rep.InitPath())
			}
		}
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("decrypt state unreadable", "channel", r.channelID, "path", statePath, "err", err)
	}

	// Stored as the origin produced it: say why, if it is encrypted.
	var inits []repInit
	for _, rep := range as.Reps {
		data, err := os.ReadFile(rep.InitPath())
		if err != nil {
			continue
		}
		inits = append(inits, repInit{repID: rep.RepID, data: data})
	}
	r.mu.RLock()
	d := decide(inits, r.keys)
	r.mu.RUnlock()
	r.keepDecided(key, d)
	if d.warning != nil && d.warning.Kind != KindMissingKey {
		r.record(key, *d.warning)
	}
}

// reclearInit rewrites the init at path as a clear one if it is not already.
func (r *Registry) reclearInit(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	clear, err := cenc.ClearInit(data)
	if err != nil {
		slog.Warn("decrypted AdaptationSet has an init that cannot be cleared", "channel", r.channelID, "path", path, "err", err)
		return
	}
	if bytes.Equal(clear, data) {
		return
	}
	if err := store.Write(path, clear); err != nil {
		slog.Warn("rewrite clear init failed", "channel", r.channelID, "path", path, "err", err)
	}
}

// prepareInit returns the bytes to store as the init of task's
// representation, given orig, the init as the origin serves it. It decides
// task's AdaptationSet if nothing has yet:
//
//   - a decrypted AdaptationSet gets a clear init; a representation the
//     decision did not cover is added to it if a key is held for its KID,
//     and fails otherwise, so the AdaptationSet never mixes the two;
//   - one that already stores media or inits (held is true, or a
//     representation directory of it is not empty), or that this run
//     already decided to keep, gets orig, and initStored wakes the
//     converter when orig's KID has a key or orig is clear, since the stored
//     AdaptationSet may be convertible once this init is stored;
//   - a new one gets every representation's init (fetch, for those of
//     task.ASInits other than task's own) and is decrypted when every KID has
//     a key and every scheme is supported: decrypt.json is written before the
//     clear init is returned. Otherwise it is kept and Warnings says why.
func (r *Registry) prepareInit(ctx context.Context, task *queue.SegmentTask, orig []byte, held bool, fetch FetchInit) ([]byte, error) {
	key := asKeyOf(task)
	defer r.asLock(key)()

	r.mu.RLock()
	st, decrypted := r.decrypted[key]
	_, kept := r.kept[key]
	r.mu.RUnlock()

	if decrypted {
		if _, ok := st.Reps[task.RepID]; !ok {
			if err := r.addRep(key, task, st, orig); err != nil {
				return nil, err
			}
		}
		return cenc.ClearInit(orig)
	}
	loc := location(r.dataDir, r.channelID, task)
	if kept || held || repDirsHoldFiles(loc.ASDir()) {
		// Stored as ciphertext, but perhaps convertible now.
		r.mu.RLock()
		d := decide([]repInit{{repID: task.RepID, data: orig}}, r.keys)
		r.mu.RUnlock()
		r.keepDecided(key, d)
		// A clear init can complete one too: every representation's init
		// must be stored (convertible), so the converter is woken only once
		// this one is (initStored).
		if d.warning == nil {
			r.mu.Lock()
			r.wakeOnStore[repKey{key, task.RepID}] = true
			r.mu.Unlock()
		}
		return orig, nil
	}

	inits := []repInit{{repID: task.RepID, data: orig}}
	for _, ref := range task.ASInits {
		if ref.RepID == task.RepID {
			continue
		}
		data, err := fetchWithRetry(ctx, fetch, ref)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.mu.Lock()
			for _, in := range inits {
				r.markSeen(cenc.JudgeInit(in.data, nil).KIDs)
			}
			r.mu.Unlock()
			r.keep(key, nil)
			r.record(key, Warning{Kind: KindMalformed,
				Message: fmt.Sprintf("init of representation %s unavailable, so the AdaptationSet is kept encrypted: %v", ref.RepID, err)})
			return orig, nil
		}
		inits = append(inits, repInit{repID: ref.RepID, data: data})
	}

	r.mu.RLock()
	d := decide(inits, r.keys)
	r.mu.RUnlock()
	if d.warning != nil || len(d.reps) == 0 {
		r.keepDecided(key, d)
		if d.warning != nil && d.warning.Kind != KindMissingKey {
			r.record(key, *d.warning)
		}
		return orig, nil
	}
	st = asState{Reps: d.reps}
	if err := writeState(loc.ASDir(), st); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.decrypted[key] = st
	r.markSeen(d.kids)
	r.mu.Unlock()
	r.generation.Add(1)
	slog.Info("decrypting AdaptationSet during ingest", "channel", r.channelID,
		"period", key.PeriodID, "as", key.ASID, "reps", len(st.Reps))
	return cenc.ClearInit(orig)
}

// addRep adds a representation the decision of decrypted AdaptationSet key
// did not cover. One it cannot decrypt is refused: recorded in
// decrypt.json, so it stays hidden across a restart, with a warning. One it
// can is accepted, which ends an earlier refusal and its part of the
// missing_key warning. Caller holds key's AS lock.
func (r *Registry) addRep(key ASKey, task *queue.SegmentTask, st asState, orig []byte) error {
	r.mu.RLock()
	d := decide([]repInit{{repID: task.RepID, data: orig}}, r.keys)
	r.mu.RUnlock()
	r.mu.Lock()
	r.markSeen(d.kids)
	r.mu.Unlock()
	asDir := location(r.dataDir, r.channelID, task).ASDir()
	r.noteDir(key, asDir)
	wasRefused := slices.Contains(st.Refused, task.RepID)
	if d.warning != nil {
		refusal := fmt.Errorf("representation %s cannot join decrypted AdaptationSet %s: %s", task.RepID, key.ASID, d.warning.Message)
		missing := slices.Clone(d.missing)
		next := st
		var err error
		if !wasRefused || !slices.Equal(st.RefusedKIDs[task.RepID], missing) {
			next = st.clone()
			if !wasRefused {
				next.Refused = append(next.Refused, task.RepID)
			}
			if next.RefusedKIDs == nil {
				next.RefusedKIDs = make(map[string][]cenc.KID)
			}
			next.RefusedKIDs[task.RepID] = missing
			if err = writeState(asDir, next); err != nil {
				// The refusal still holds; only a restart forgets it.
				slog.Warn("refused representation not recorded on disk", "channel", r.channelID,
					"period", key.PeriodID, "as", key.ASID, "rep", task.RepID, "err", err)
			}
		}
		r.mu.Lock()
		r.decrypted[key] = next
		// The warning is recorded with the refusal, so whoever sees it also
		// sees the representation hidden; a missing_key one follows from it.
		if d.warning.Kind != KindMissingKey {
			r.recordLocked(key, *d.warning)
		}
		r.mu.Unlock()
		if !wasRefused {
			r.generation.Add(1)
		}
		return errors.Join(refusal, err)
	}
	tp, encrypted := d.reps[task.RepID]
	if !encrypted && !wasRefused {
		return nil // a clear representation needs no entry
	}
	next := st.clone()
	if encrypted {
		next.Reps[task.RepID] = tp
	}
	next.Refused = slices.DeleteFunc(next.Refused, func(id string) bool { return id == task.RepID })
	delete(next.RefusedKIDs, task.RepID)
	if len(next.RefusedKIDs) == 0 {
		next.RefusedKIDs = nil
	}
	if err := writeState(asDir, next); err != nil {
		return err
	}
	r.mu.Lock()
	r.decrypted[key] = next
	if wasRefused {
		r.generation.Add(1)
	}
	r.mu.Unlock()
	return nil
}

// missingOf returns the missing_key warning of decrypted AdaptationSet as,
// whose state is st, from what still needs a key it lacks: its refused
// representations and its withheld segments. A KID is listed while either
// needs it and no key for it is held; there is no warning once none is
// listed. Caller holds r.mu.
func (r *Registry) missingOf(as ASKey, st asState) (Warning, bool) {
	var kids []cenc.KID
	var refused, withheld []string
	note := func(ks []cenc.KID) bool {
		lacking := false
		for _, k := range ks {
			if _, held := r.keys[k]; held {
				continue
			}
			lacking = true
			if !slices.Contains(kids, k) {
				kids = append(kids, k)
			}
		}
		return lacking
	}
	for id, ks := range st.RefusedKIDs {
		if slices.Contains(st.Refused, id) && note(ks) {
			refused = append(refused, id)
		}
	}
	for id, ks := range st.Withheld {
		if note(ks) {
			withheld = append(withheld, id)
		}
	}
	if len(kids) == 0 {
		return Warning{}, false
	}
	w := missingKeyWarning(kids, refused, withheld)
	w.Period, w.AdaptationSet = as.PeriodID, as.ASID
	return w, true
}

// clone returns a copy of st that shares nothing with it.
func (st asState) clone() asState {
	out := asState{Reps: make(map[string]cenc.TrackProtection, len(st.Reps)+1), URLVersion: st.URLVersion,
		Refused: slices.Clone(st.Refused), RefusedKIDs: cloneKIDLists(st.RefusedKIDs),
		Withheld: cloneKIDLists(st.Withheld)}
	for id, p := range st.Reps {
		out.Reps[id] = p
	}
	return out
}

// cloneKIDLists returns a copy of m that shares nothing with it, or nil for
// an empty m.
func cloneKIDLists(m map[string][]cenc.KID) map[string][]cenc.KID {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string][]cenc.KID, len(m))
	for id, kids := range m {
		out[id] = slices.Clone(kids)
	}
	return out
}

// keep records that key is stored as the origin produced it, with need
// among the KIDs its inits need.
func (r *Registry) keep(key ASKey, need []cenc.KID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	kids := r.kept[key]
	for _, k := range need {
		if !slices.Contains(kids, k) {
			kids = append(kids, k)
		}
	}
	r.kept[key] = kids
}

// keepDecided keeps key as d decided it, marking the KIDs of its inits
// seen. They count as needed unless d failed for a reason other than a
// missing key.
func (r *Registry) keepDecided(key ASKey, d decision) {
	var need []cenc.KID
	if d.warning == nil || d.warning.Kind == KindMissingKey {
		need = d.kids
	}
	r.keep(key, need)
	r.mu.Lock()
	r.markSeen(d.kids)
	r.mu.Unlock()
}

// markSeen records kids as used by this channel's inits. Caller holds r.mu.
func (r *Registry) markSeen(kids []cenc.KID) {
	for _, k := range kids {
		r.seen[k] = true
	}
}

// DecryptSegment decrypts, in place, the media segment seg of task's
// representation when its AdaptationSet is decrypted, and leaves it as it
// is otherwise. Each sample takes the key of the KID its seig sample group
// or tenc names from the keys held now, so a sample whose group rotates to
// a KID added since is decrypted too.
//
// A segment that cannot be decrypted must not be stored, since its
// AdaptationSet is clear; the error says why, and a warning records it. One
// whose samples rotate to KIDs without a key is withheld: those KIDs join
// the AdaptationSet's missing_key warning and its decrypt.json, and the
// representation is retried once one of their keys is added, until a
// segment of it decrypts with that key.
func (r *Registry) DecryptSegment(task *queue.SegmentTask, seg []byte) error {
	as := asKeyOf(task)
	r.mu.RLock()
	tp, ok := r.decrypted[as].Reps[task.RepID]
	r.mu.RUnlock()
	if !ok {
		return nil
	}
	// DecryptSegment looks each KID up once.
	var used []cenc.KID
	err := cenc.DecryptSegment(seg, tp, func(kid cenc.KID) ([16]byte, bool) {
		k, ok := r.Key(kid)
		if ok {
			used = append(used, kid)
		}
		return k, ok
	})
	if err != nil {
		r.segmentFailed(task, err)
		return err
	}
	r.segmentDecrypted(task, used)
	return nil
}

// segmentFailed records why a segment of task's representation was not
// decrypted.
func (r *Registry) segmentFailed(task *queue.SegmentTask, err error) {
	as := asKeyOf(task)
	mk := (*cenc.MissingKeyError)(nil)
	if !errors.As(err, &mk) {
		kind := KindMalformed
		if errors.Is(err, cenc.ErrUnsupportedScheme) {
			kind = KindUnsupportedScheme
		}
		r.record(as, Warning{Kind: kind,
			Message: fmt.Sprintf("segment %d of representation %s not decrypted: %v", task.SegNo, task.RepID, err)})
		return
	}
	r.updateWithheld(task, func(kids []cenc.KID) []cenc.KID {
		for _, kid := range mk.KIDs {
			if !slices.Contains(kids, kid) {
				kids = append(kids, kid)
			}
		}
		return kids
	}, mk.KIDs)
}

// segmentDecrypted reports that a segment of task's representation was
// decrypted with the keys of kids, which a fragment's own seig sample group
// can name though no init does: they count as used (key_unmatched). A KID
// the representation's segments were withheld for stays withheld: one
// decrypted segment says nothing of the others, so only Refetched, once a
// VOD holds every segment, ends it.
func (r *Registry) segmentDecrypted(_ *queue.SegmentTask, kids []cenc.KID) {
	r.mu.RLock()
	unseen := slices.ContainsFunc(kids, func(k cenc.KID) bool { return !r.seen[k] })
	r.mu.RUnlock()
	if !unseen {
		return
	}
	r.mu.Lock()
	r.markSeen(kids)
	r.mu.Unlock()
}

// updateWithheld replaces the withheld KIDs of task's representation with
// what change makes of a copy of them, marks seen as used, and rewrites
// decrypt.json when the list changed. change may be called more than once.
func (r *Registry) updateWithheld(task *queue.SegmentTask, change func([]cenc.KID) []cenc.KID, seen []cenc.KID) {
	as := asKeyOf(task)
	// plan returns as's state and what change makes of the withheld list,
	// and whether that differs from it. Caller holds r.mu.
	plan := func() (asState, []cenc.KID, bool) {
		st, ok := r.decrypted[as]
		if !ok {
			return st, nil, false
		}
		before := st.Withheld[task.RepID]
		after := change(slices.Clone(before))
		slices.SortFunc(after, func(a, b cenc.KID) int { return bytes.Compare(a[:], b[:]) })
		return st, after, !slices.Equal(before, after)
	}
	// The common case, every KID seen and the list unchanged, takes one
	// read lock.
	r.mu.RLock()
	_, _, changed := plan()
	unseen := slices.ContainsFunc(seen, func(k cenc.KID) bool { return !r.seen[k] })
	r.mu.RUnlock()
	if !changed && !unseen {
		return
	}
	// Every writer of a decrypted AdaptationSet's decrypt.json holds its
	// lock, so the state read under it stays current until written.
	defer r.asLock(as)()
	r.mu.Lock()
	r.markSeen(seen)
	st, after, changed := plan()
	r.mu.Unlock()
	if !changed {
		return
	}
	next := st.clone()
	if next.Withheld == nil {
		next.Withheld = make(map[string][]cenc.KID)
	}
	if len(after) == 0 {
		delete(next.Withheld, task.RepID)
	} else {
		next.Withheld[task.RepID] = after
	}
	dir := location(r.dataDir, r.channelID, task).ASDir()
	r.noteDir(as, dir)
	if err := writeState(dir, next); err != nil {
		// The warning still says what is withheld; only a restart forgets.
		slog.Warn("withheld segments not recorded on disk", "channel", r.channelID,
			"period", as.PeriodID, "as", as.ASID, "rep", task.RepID, "err", err)
	}
	r.mu.Lock()
	r.decrypted[as] = next
	r.mu.Unlock()
}

func (r *Registry) record(as ASKey, w Warning) {
	r.mu.Lock()
	r.recordLocked(as, w)
	r.mu.Unlock()
}

// recordLocked sets as's warning of w's kind. Caller holds r.mu.
func (r *Registry) recordLocked(as ASKey, w Warning) {
	w.Period, w.AdaptationSet = as.PeriodID, as.ASID
	r.notes[warningKey{as: as, kind: w.Kind}] = w
}

// A sibling init is fetched this many times, this far apart at first.
const siblingAttempts = 3

var siblingBackoff = time.Second

func fetchWithRetry(ctx context.Context, fetch FetchInit, ref queue.InitRef) ([]byte, error) {
	if fetch == nil {
		return nil, errors.New("no init fetcher")
	}
	backoff := siblingBackoff
	for attempt := 1; ; attempt++ {
		data, err := fetch(ctx, ref)
		if err == nil || attempt >= siblingAttempts || ctx.Err() != nil {
			return data, err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
	}
}

// StoreInit stores the init of task's representation, given orig, the init
// as the origin serves it, in one step: it holds off a conversion of the
// AdaptationSet from swapping its directory, decides what to store
// (prepareInit), has write store it, and only if write succeeds wakes
// the converter where the stored init may complete a conversion. write's error is
// returned as it is.
func (r *Registry) StoreInit(ctx context.Context, task *queue.SegmentTask, orig []byte, held bool, fetch FetchInit, write func(init []byte) error) error {
	defer r.holdInit(asKeyOf(task))()
	init, err := r.prepareInit(ctx, task, orig, held, fetch)
	if err != nil {
		return fmt.Errorf("prepare init for decryption: %w", err)
	}
	if err := write(init); err != nil {
		return err
	}
	r.initStored(task)
	return nil
}

// asKeyOf names the AdaptationSet of task's representation.
func asKeyOf(task *queue.SegmentTask) ASKey {
	return ASKey{PeriodID: task.PeriodID, ASID: task.ASID}
}

func location(dataDir, channelID string, task *queue.SegmentTask) store.RepLocation {
	return store.RepLocation{
		DataDir: dataDir, ChannelID: channelID,
		PeriodID: task.PeriodID, MediaType: task.MediaType, ASID: task.ASID, RepID: task.RepID,
	}
}

// repDirsHoldFiles reports whether any representation directory of the
// AdaptationSet directory asDir holds a file.
func repDirsHoldFiles(asDir string) bool {
	reps, err := os.ReadDir(asDir)
	if err != nil {
		return false
	}
	for _, rep := range reps {
		if !rep.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(asDir, rep.Name()))
		if err == nil && slices.ContainsFunc(files, func(f os.DirEntry) bool { return !f.IsDir() }) {
			return true
		}
	}
	return false
}

func writeState(asDir string, st asState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := store.WriteDurable(filepath.Join(asDir, StateFileName), data, 0o644); err != nil {
		return fmt.Errorf("write decrypt state: %w", err)
	}
	return nil
}
