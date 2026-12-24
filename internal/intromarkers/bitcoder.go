package intromarkers

// A binary arithmetic coder over adaptive bit probabilities. It works in
// integers only, so every architecture produces and reads the same bytes.
// Changing anything here, or how packed_payload.go models its bits, changes
// the stored encoding: give it a new packed suffix instead.

// bitModel estimates how likely the next bit in one context is a one.
type bitModel struct {
	p     uint16 // probability of a one, in 1/65536
	count uint8  // bits seen, up to bitModelSettled
}

const (
	// bitModelSettled is how many bits a model averages over. Early bits move
	// it fast; from here on each moves it by about 1/120.
	bitModelSettled = 120
	// bitModelFloor keeps a bit the model did not expect codable.
	bitModelFloor = 256
)

// bitModelRates[n] is how far, in 1/65536, bit n+1 moves a model: 1/(n+1.6).
var bitModelRates = func() (rates [bitModelSettled + 1]uint32) {
	for n := range rates {
		rates[n] = 655360 / uint32(10*n+16)
	}
	return rates
}()

func newBitModels(n int) []bitModel {
	models := make([]bitModel, n)
	for i := range models {
		models[i].p = 1 << 15
	}
	return models
}

func (m *bitModel) split(low, high uint32) uint32 {
	p := min(max(uint32(m.p), bitModelFloor), 1<<16-bitModelFloor)
	return low + uint32(uint64(high-low)*uint64(p)>>16) //nolint:gosec // Below high-low.
}

// learn moves m toward bit, which is 0 or 1, without a branch: coded bits are
// unpredictable by design, so a branch on one is mispredicted often.
func (m *bitModel) learn(bit uint32) {
	rate := bitModelRates[m.count]
	if m.count < bitModelSettled {
		m.count++
	}
	p, one := uint32(m.p), -bit
	p += (1<<16-1-p)*rate>>16&one - p*rate>>16&^one
	m.p = uint16(p) //nolint:gosec // A step never leaves 0 to 65535.
}

// bitEncoder appends coded bits to out. The interval [low, high] narrows with
// every bit; its leading bytes are written once both ends agree on them.
type bitEncoder struct {
	low, high uint32
	out       []byte
}

func newBitEncoder(out []byte) *bitEncoder {
	return &bitEncoder{high: 1<<32 - 1, out: out}
}

func (e *bitEncoder) encode(m *bitModel, bit uint32) {
	mid := m.split(e.low, e.high)
	if bit == 1 {
		e.high = mid
	} else {
		e.low = mid + 1
	}
	m.learn(bit)
	for (e.low^e.high)>>24 == 0 {
		e.out = append(e.out, byte(e.high>>24))
		e.low, e.high = e.low<<8, e.high<<8|0xff
	}
}

// finish writes enough of the interval to identify it and returns the output.
// A decoder reads zeros past the end, so high's leading byte, then zeros,
// must land in the interval: it does, since low's leading byte is smaller.
func (e *bitEncoder) finish() []byte {
	if e.low == 0 {
		return e.out
	}
	return append(e.out, byte(e.high>>24))
}
