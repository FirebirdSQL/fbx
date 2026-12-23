package auth

import (
	"crypto/sha1"
	"math/big"
)

const srpKeySize = 128

// srpClientProofGroupTermBytes is H(N)^H(g) mod N for the fixed Firebird SRP group.
var srpClientProofGroupTermBytes = func() []byte {
	hashPrime := srpBytesToBigInt(srpBigIntToSha1(srpPrime))
	hashGenerator := srpBytesToBigInt(srpBigIntToSha1(srpGenerator))
	return new(big.Int).Exp(hashPrime, hashGenerator, srpPrime).Bytes()
}()

func srpSha1StringAsFieldBytes(s string) []byte {
	sum := sha1.Sum([]byte(s))
	return srpDigestAsFieldBytes(sum[:])
}

func srpDigestAsFieldBytes(digest []byte) []byte {
	i := 0
	for i < len(digest) && digest[i] == 0 {
		i++
	}
	if i == len(digest) {
		return []byte{}
	}
	return digest[i:]
}

func srpPad(v *big.Int) []byte {
	buf := make([]byte, srpKeySize)
	var m big.Int
	n := new(big.Int).Add(new(big.Int), v)

	for i := range buf {
		buf[i] = byte(m.And(m.SetInt64(255), n).Int64())
		n = n.Div(n, m.SetInt64(256))
	}

	for i, j := 0, len(buf)-1; i < j; i, j = i+1, j-1 {
		buf[i], buf[j] = buf[j], buf[i]
	}

	i := 0
	for i < len(buf) && buf[i] == 0 {
		i++
	}
	return buf[i:]
}

func srpBytesToBigInt(v []byte) *big.Int {
	return new(big.Int).SetBytes(v)
}

func srpBigIntToSha1(n *big.Int) []byte {
	sum := sha1.Sum(n.Bytes())
	return sum[:]
}

func srpStringHash(s string) *big.Int {
	sum := sha1.Sum([]byte(s))
	return new(big.Int).SetBytes(sum[:])
}

func srpUserHash(salt []byte, user, password string) *big.Int {
	inner := sha1.Sum([]byte(user + ":" + password))
	h := sha1.New()
	h.Write(salt)
	h.Write(inner[:])
	return new(big.Int).SetBytes(h.Sum(nil))
}