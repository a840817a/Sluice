package mp4frag

import "github.com/a840817a/sluice/internal/mp4box"

// ReadTrex reads an init segment's mvex defaults, by track ID: what Read
// takes as each track's last fallback. An init without mvex has none, which
// is not an error; one without moov, or with a trex too short for its
// fields, is malformed.
func ReadTrex(init []byte) (map[uint32]Trex, error) {
	top, err := mp4box.Parse(init, 0, len(init))
	if err != nil {
		return nil, err
	}
	moov, ok := mp4box.Child(top, "moov")
	if !ok {
		return nil, mp4box.Malformed("init without moov")
	}
	kids, err := mp4box.Children(init, moov, 0)
	if err != nil {
		return nil, err
	}
	out := map[uint32]Trex{}
	mvex, ok := mp4box.Child(kids, "mvex")
	if !ok {
		return out, nil
	}
	mx, err := mp4box.Children(init, mvex, 0)
	if err != nil {
		return nil, err
	}
	for _, b := range mx {
		if b.Type != "trex" {
			continue
		}
		r := mp4box.NewReader(init, b.Body+4, b.End) // after version and flags
		id := r.U32()
		t := Trex{SampleDescriptionIndex: r.U32(), Duration: r.U32(), Size: r.U32(), Flags: r.U32()}
		if r.Err != nil {
			return nil, r.Err
		}
		out[id] = t
	}
	return out, nil
}
