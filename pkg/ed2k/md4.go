package ed2k

import (
	"encoding/binary"
	"hash"
	"math/bits"
)

const (
	md4BlockSize = 64
	md4Size      = 16
)

type md4Digest struct {
	s   [4]uint32
	x   [md4BlockSize]byte
	nx  int
	len uint64
}

// NewMD4 returns a new pure-Go RFC 1320 MD4 hash.Hash.
func NewMD4() hash.Hash {
	d := new(md4Digest)
	d.Reset()
	return d
}

func (d *md4Digest) Reset() {
	d.s[0] = 0x67452301
	d.s[1] = 0xefcdab89
	d.s[2] = 0x98badcfe
	d.s[3] = 0x10325476
	d.nx = 0
	d.len = 0
}

func (d *md4Digest) Size() int      { return md4Size }
func (d *md4Digest) BlockSize() int { return md4BlockSize }

func (d *md4Digest) Write(p []byte) (int, error) {
	nn := len(p)
	d.len += uint64(nn)
	if d.nx > 0 {
		n := copy(d.x[d.nx:], p)
		d.nx += n
		if d.nx == md4BlockSize {
			d.block(d.x[:])
			d.nx = 0
		}
		p = p[n:]
	}
	for len(p) >= md4BlockSize {
		d.block(p[:md4BlockSize])
		p = p[md4BlockSize:]
	}
	if len(p) > 0 {
		d.nx = copy(d.x[:], p)
	}
	return nn, nil
}

func (d *md4Digest) Sum(in []byte) []byte {
	// Make a copy so calling Sum doesn't mutate ongoing writes.
	d0 := *d
	bitLen := d0.len << 3
	var pad [md4BlockSize]byte
	pad[0] = 0x80
	if d0.len%64 < 56 {
		_, _ = d0.Write(pad[:56-d0.len%64])
	} else {
		_, _ = d0.Write(pad[:64+56-d0.len%64])
	}
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], bitLen)
	_, _ = d0.Write(lenBuf[:])

	var out [md4Size]byte
	binary.LittleEndian.PutUint32(out[0:4], d0.s[0])
	binary.LittleEndian.PutUint32(out[4:8], d0.s[1])
	binary.LittleEndian.PutUint32(out[8:12], d0.s[2])
	binary.LittleEndian.PutUint32(out[12:16], d0.s[3])
	return append(in, out[:]...)
}

func (d *md4Digest) block(p []byte) {
	var x [16]uint32
	for i := 0; i < 16; i++ {
		x[i] = binary.LittleEndian.Uint32(p[i*4 : i*4+4])
	}

	a, b, c, dd := d.s[0], d.s[1], d.s[2], d.s[3]

	// Round 1
	r1 := [16]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	s1 := [4]int{3, 7, 11, 19}
	for i := 0; i < 16; i += 4 {
		a = bits.RotateLeft32(a+((b&c)|(^b&dd))+x[r1[i]], s1[0])
		dd = bits.RotateLeft32(dd+((a&b)|(^a&c))+x[r1[i+1]], s1[1])
		c = bits.RotateLeft32(c+((dd&a)|(^dd&b))+x[r1[i+2]], s1[2])
		b = bits.RotateLeft32(b+((c&dd)|(^c&a))+x[r1[i+3]], s1[3])
	}

	// Round 2
	r2 := [16]int{0, 4, 8, 12, 1, 5, 9, 13, 2, 6, 10, 14, 3, 7, 11, 15}
	s2 := [4]int{3, 5, 9, 13}
	for i := 0; i < 16; i += 4 {
		a = bits.RotateLeft32(a+((b&c)|(b&dd)|(c&dd))+x[r2[i]]+0x5a827999, s2[0])
		dd = bits.RotateLeft32(dd+((a&b)|(a&c)|(b&c))+x[r2[i+1]]+0x5a827999, s2[1])
		c = bits.RotateLeft32(c+((dd&a)|(dd&b)|(a&b))+x[r2[i+2]]+0x5a827999, s2[2])
		b = bits.RotateLeft32(b+((c&dd)|(c&a)|(dd&a))+x[r2[i+3]]+0x5a827999, s2[3])
	}

	// Round 3
	r3 := [16]int{0, 8, 4, 12, 2, 10, 6, 14, 1, 9, 5, 13, 3, 11, 7, 15}
	s3 := [4]int{3, 9, 11, 15}
	for i := 0; i < 16; i += 4 {
		a = bits.RotateLeft32(a+(b^c^dd)+x[r3[i]]+0x6ed9eba1, s3[0])
		dd = bits.RotateLeft32(dd+(a^b^c)+x[r3[i+1]]+0x6ed9eba1, s3[1])
		c = bits.RotateLeft32(c+(dd^a^b)+x[r3[i+2]]+0x6ed9eba1, s3[2])
		b = bits.RotateLeft32(b+(c^dd^a)+x[r3[i+3]]+0x6ed9eba1, s3[3])
	}

	d.s[0] += a
	d.s[1] += b
	d.s[2] += c
	d.s[3] += dd
}
