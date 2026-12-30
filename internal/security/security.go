package security

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// IDAlphabet omits visually ambiguous characters (0/O/1/l/i).
	IDAlphabet   = "23456789abcdefghjkmnpqrstuvwxyz"
	IDLength     = 10
	pbkdf2Rounds = 60000
	pbkdf2KeyLen = 32
)

func randomFromAlphabet(alphabet string, length int) string {
	out := make([]byte, length)
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out)
}

func NewShareID() string {
	return randomFromAlphabet(IDAlphabet, IDLength)
}

func TokenURLSafe(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func TokenHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func NewManageToken() string { return TokenURLSafe(24) }
func NewOTAToken() string    { return TokenURLSafe(24) }

func RandomExtractCode(digits int) string {
	if digits <= 0 {
		digits = 4
	}
	return randomFromAlphabet("0123456789", digits)
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2-HMAC-SHA256 using only Go stdlib,
// matching Python's hashlib.pbkdf2_hmac("sha256", ..., 60_000) byte-for-byte.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	hashLen := sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockIdx [4]byte

	for block := 1; block <= numBlocks; block++ {
		binary.BigEndian.PutUint32(blockIdx[:], uint32(block))
		prf := hmac.New(sha256.New, password)
		prf.Write(salt)
		prf.Write(blockIdx[:])
		u := prf.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)

		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

// HashExtractCode returns (hashHex, saltHex), compatible with Python bfs/security.py.
func HashExtractCode(code string) (string, string) {
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		panic(err)
	}
	digest := pbkdf2SHA256([]byte(code), saltBytes, pbkdf2Rounds, pbkdf2KeyLen)
	return hex.EncodeToString(digest), hex.EncodeToString(saltBytes)
}

func VerifyExtractCode(code, expectedHash, saltHex string) bool {
	if expectedHash == "" || saltHex == "" {
		return true
	}
	saltBytes, err := hex.DecodeString(saltHex)
	if err != nil {
		return false
	}
	digest := pbkdf2SHA256([]byte(code), saltBytes, pbkdf2Rounds, pbkdf2KeyLen)
	return hmac.Equal([]byte(hex.EncodeToString(digest)), []byte(expectedHash))
}

// LoadSecret loads or generates the persistent server signing secret.
func LoadSecret(path string) ([]byte, error) {
	if data, err := os.ReadFile(path); err == nil {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) > 0 {
			return trimmed, nil
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	hexSecret := []byte(hex.EncodeToString(raw))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, hexSecret, 0o600); err != nil {
		return nil, err
	}
	return hexSecret, nil
}

func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func IssueTicket(secret []byte, shareID string, ttlSeconds int) string {
	expires := time.Now().Unix() + int64(ttlSeconds)
	payload := fmt.Sprintf("%s.%d", shareID, expires)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return fmt.Sprintf("%d.%s", expires, b64(mac.Sum(nil)))
}

func VerifyTicket(secret []byte, shareID, ticket string) bool {
	if ticket == "" {
		return false
	}
	dot := strings.IndexByte(ticket, '.')
	if dot <= 0 {
		return false
	}
	expiresRaw := ticket[:dot]
	sig := ticket[dot+1:]
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	if err != nil {
		return false
	}
	if expires < time.Now().Unix() {
		return false
	}
	payload := fmt.Sprintf("%s.%d", shareID, expires)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	expected := b64(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(sig))
}

func CookieName(shareID string) string {
	return "bfs_unlock_" + shareID
}

func HMACEq(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}
