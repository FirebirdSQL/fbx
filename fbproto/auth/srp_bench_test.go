package auth

import (
	"math/big"
	"testing"
)

func benchmarkSRPInputs(b *testing.B) (*srpEngine, string, string, []byte, *big.Int, *big.Int, *big.Int) {
	b.Helper()

	engine, err := newSRPEngine(srpNameSHA256)
	if err != nil {
		b.Fatal(err)
	}

	user := "SYSDBA"
	password := "masterkey"
	salt := mustDecodeHex(b, testSaltHex)
	clientPrivate := mustBigIntFromHex(testClientPrivateHex)
	serverPrivate := mustBigIntFromHex(testServerPrivateHex)
	clientPublic := engine.PublicClientKey(clientPrivate)
	verifier := engine.Verifier(user, password, salt)
	serverPublic := engine.PublicServerKey(verifier, serverPrivate)

	return engine, user, password, salt, clientPublic, serverPublic, clientPrivate
}

func BenchmarkSRPClientSessionKey(b *testing.B) {
	engine, user, password, salt, clientPublic, serverPublic, clientPrivate := benchmarkSRPInputs(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := engine.ClientSessionKey(user, password, salt, clientPublic, serverPublic, clientPrivate); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSRPClientProof(b *testing.B) {
	engine, user, _, salt, clientPublic, serverPublic, clientPrivate := benchmarkSRPInputs(b)

	key, err := engine.ClientSessionKey("SYSDBA", "masterkey", salt, clientPublic, serverPublic, clientPrivate)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = engine.ClientProof(user, salt, clientPublic, serverPublic, key)
	}
}

func BenchmarkSRPClientSessionKeyAndProof(b *testing.B) {
	engine, user, password, salt, clientPublic, serverPublic, clientPrivate := benchmarkSRPInputs(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k, err := engine.ClientSessionKey(user, password, salt, clientPublic, serverPublic, clientPrivate)
		if err != nil {
			b.Fatal(err)
		}
		_ = engine.ClientProof(user, salt, clientPublic, serverPublic, k)
	}
}

func BenchmarkGetClientProofForVariant(b *testing.B) {
	_, user, password, salt, clientPublic, serverPublic, clientPrivate := benchmarkSRPInputs(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := getClientProofForVariant(srpNameSHA256, user, password, salt, clientPublic, serverPublic, clientPrivate); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNewSrp256AuthPlugin(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = NewSrp256AuthPlugin()
	}
}