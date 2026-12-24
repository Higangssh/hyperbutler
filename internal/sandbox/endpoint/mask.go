package endpoint

import "bytes"

// mask replaces a key in a stream by as many '*'. A key has no '*' (cred.CheckKey), so what it
// writes can make no new one.
type mask struct {
	key   []byte
	held  []byte // the end of what came, if it can be the start of the key
	found uint64
}

func newMask(key string) *mask { return &mask{key: []byte(key)} }

// next takes a piece of the stream and returns what can go on. It keeps back only what can still
// become the key, which is never a line break. The result is good until the next call.
func (m *mask) next(b []byte) []byte {
	b = append(m.held, b...)
	for at := 0; ; {
		i := bytes.Index(b[at:], m.key)
		if i < 0 {
			break
		}
		at += i
		for range m.key {
			b[at] = '*'
			at++
		}
		m.found++
	}
	n := len(b)
	for i := max(0, len(b)-len(m.key)+1); i < len(b); i++ {
		if bytes.HasPrefix(m.key, b[i:]) {
			n = i
			break
		}
	}
	m.held = bytes.Clone(b[n:])
	return b[:n]
}

// rest returns what was kept back, once the stream has ended.
func (m *mask) rest() []byte {
	b := m.held
	m.held = nil
	return b
}
