package icloud

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"golang.org/x/crypto/pbkdf2"
)

// RFC 5054 2048-bit safe prime N and generator g=2 used by Apple IDMS SRP-6a.
const srpNHex = "AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050" +
	"A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50" +
	"E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B8" +
	"55F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773B" +
	"CA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748" +
	"544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB3786160279004E57AE6" +
	"AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB6" +
	"94B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F9E4AFF73"

var (
	srpN     *big.Int
	srpG     = big.NewInt(2)
	srpK     *big.Int
	srpWidth int
)

func init() {
	var ok bool
	srpN, ok = new(big.Int).SetString(srpNHex, 16)
	if !ok {
		panic("invalid SRP prime N")
	}
	srpWidth = len(srpN.Bytes()) // 256 bytes
	srpK = new(big.Int).SetBytes(hashPadded(srpWidth, srpN.Bytes(), srpG.Bytes()))
}

func padLeft(b []byte, width int) []byte {
	if len(b) >= width {
		return b
	}
	out := make([]byte, width)
	copy(out[width-len(b):], b)
	return out
}

func hashPadded(width int, chunks ...[]byte) []byte {
	h := sha256.New()
	for _, c := range chunks {
		h.Write(padLeft(c, width))
	}
	return h.Sum(nil)
}

func hashNXorG() []byte {
	hN := sha256.Sum256(srpN.Bytes())
	hG := sha256.Sum256(padLeft(srpG.Bytes(), srpWidth))
	out := make([]byte, len(hN))
	for i := range out {
		out[i] = hN[i] ^ hG[i]
	}
	return out
}

// SRPProtocol identifies Apple's password key-derivation protocol.
type SRPProtocol string

const (
	SRPProtocolS2K   SRPProtocol = "s2k"
	SRPProtocolS2KFO SRPProtocol = "s2k_fo"

	minSRPIterations = 1000
	maxSRPIterations = 1_000_000
	minSRPSaltBytes  = 8
)

// EncodeSRPPassword derives Apple's 32-byte PBKDF2-HMAC-SHA256 password key.
func EncodeSRPPassword(password string, salt []byte, iterations int, protocol SRPProtocol) ([]byte, error) {
	if len(salt) < minSRPSaltBytes {
		return nil, fmt.Errorf("SRP salt too short (%d bytes; minimum %d)", len(salt), minSRPSaltBytes)
	}
	if iterations < minSRPIterations || iterations > maxSRPIterations {
		return nil, fmt.Errorf("SRP PBKDF2 iterations %d out of allowed bounds [%d, %d]", iterations, minSRPIterations, maxSRPIterations)
	}
	pwHash := sha256.Sum256([]byte(password))
	var digest []byte
	switch protocol {
	case SRPProtocolS2K:
		digest = pwHash[:]
	case SRPProtocolS2KFO:
		digest = []byte(hex.EncodeToString(pwHash[:]))
	default:
		return nil, fmt.Errorf("unsupported SRP protocol %q", protocol)
	}
	return pbkdf2.Key(digest, salt, iterations, 32, sha256.New), nil
}

// SRPClient executes Apple's RFC-5054 SHA-256 2048-bit SRP-6a handshake (with no username in x).
type SRPClient struct {
	username string
	password string
	a        *big.Int
	A        *big.Int
}

// NewSRPClient creates an SRPClient with a fresh 256-byte ephemeral secret a.
func NewSRPClient(username, password string) (*SRPClient, error) {
	aBytes := make([]byte, 256)
	if _, err := rand.Read(aBytes); err != nil {
		return nil, err
	}
	aBytes[0] |= 0x80 // match pysrp get_random_of_length(256)
	return NewSRPClientWithSecret(username, password, aBytes), nil
}

// NewSRPClientWithSecret creates an SRPClient with a deterministic ephemeral secret (useful for tests).
func NewSRPClientWithSecret(username, password string, aBytes []byte) *SRPClient {
	a := new(big.Int).SetBytes(aBytes)
	A := new(big.Int).Exp(srpG, a, srpN)
	return &SRPClient{
		username: username,
		password: password,
		a:        a,
		A:        A,
	}
}

// PublicA returns the big-endian bytes of ephemeral public key A.
func (c *SRPClient) PublicA() []byte {
	return c.A.Bytes()
}

// ProcessChallenge computes (M1, M2, K) given Apple's SRP challenge parameters.
func (c *SRPClient) ProcessChallenge(salt, bBytes []byte, iterations int, protocol SRPProtocol) (m1, m2, key []byte, err error) {
	B := new(big.Int).SetBytes(bBytes)
	if new(big.Int).Mod(B, srpN).Sign() == 0 {
		return nil, nil, nil, errors.New("SRP-6a safety check failed: B mod N == 0")
	}

	u := new(big.Int).SetBytes(hashPadded(srpWidth, c.A.Bytes(), B.Bytes()))
	if u.Sign() == 0 {
		return nil, nil, nil, errors.New("SRP-6a safety check failed: u == 0")
	}

	derivedPw, err := EncodeSRPPassword(c.password, salt, iterations, protocol)
	if err != nil {
		return nil, nil, nil, err
	}

	// Apple uses no_username_in_x(): x = H(salt || H(":" || derivedPw))
	inner := sha256.New()
	inner.Write([]byte(":"))
	inner.Write(derivedPw)
	innerHash := inner.Sum(nil)

	outer := sha256.New()
	outer.Write(salt)
	outer.Write(innerHash)
	x := new(big.Int).SetBytes(outer.Sum(nil))

	// v = g^x mod N
	v := new(big.Int).Exp(srpG, x, srpN)

	// base = (B - k*v) mod N (always non-negative)
	kv := new(big.Int).Mul(srpK, v)
	kv.Mod(kv, srpN)
	base := new(big.Int).Sub(B, kv)
	base.Mod(base, srpN)

	// exp = a + u*x
	ux := new(big.Int).Mul(u, x)
	exp := new(big.Int).Add(c.a, ux)

	// S = base^exp mod N
	S := new(big.Int).Exp(base, exp, srpN)
	kSum := sha256.Sum256(S.Bytes())
	K := kSum[:]

	// M1 = H(H(N) xor H(g) || H(I) || s || A || B || K)
	userHash := sha256.Sum256([]byte(c.username))
	m1Hasher := sha256.New()
	m1Hasher.Write(hashNXorG())
	m1Hasher.Write(userHash[:])
	m1Hasher.Write(salt)
	m1Hasher.Write(c.A.Bytes())
	m1Hasher.Write(B.Bytes())
	m1Hasher.Write(K)
	M1 := m1Hasher.Sum(nil)

	// M2 (H_AMK) = H(A || M1 || K)
	m2Hasher := sha256.New()
	m2Hasher.Write(c.A.Bytes())
	m2Hasher.Write(M1)
	m2Hasher.Write(K)
	M2 := m2Hasher.Sum(nil)

	return M1, M2, K, nil
}
