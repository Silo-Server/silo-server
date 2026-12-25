package mpegts

// SetIDs reads the ids at the start of an H.264 unit, given its type and what
// follows its header: the id of a sequence parameter set; that of a picture
// parameter set, and which sequence parameter set it names; and which picture
// parameter set the first slice of a picture names. It is false for any other
// unit, and for one cut short.
func SetIDs(unit byte, payload []byte) (id, names int, ok bool) {
	r := &BitReader{b: Unescape(payload)}
	switch unit {
	case 7:
		r.Bits(24) // the profile, its constraints and the level
		id = int(r.ue())
	case 8:
		id = int(r.ue())
		names = int(r.ue())
	case 1, 5:
		if r.ue() != 0 {
			return 0, 0, false // a later slice
		}
		r.ue() // the slice's type
		names = int(r.ue())
	default:
		return 0, 0, false
	}
	return id, names, r.err == nil
}
