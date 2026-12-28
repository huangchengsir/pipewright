package bundle

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
)

var ErrKey = errors.New("offline: invalid key file")

// ReadKey reads an external, owner-only secret reference. The file contains
// one base64 Ed25519 seed. Neither seed nor path belongs in a delivery record.
func ReadKey(path string) (ed25519.PrivateKey, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) || info.Size() > 128 {
		return nil, ErrKey
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrKey
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	clear(raw)
	defer clear(seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, ErrKey
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func NewKey(path string) (string, error) {
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", ErrKey
	}
	defer clear(private)
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", ErrKey
	}
	seed := private.Seed()
	defer clear(seed)
	_, err = io.WriteString(dst, base64.StdEncoding.EncodeToString(seed)+"\n")
	if dst.Close() != nil || err != nil {
		return "", ErrKey
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

type Outcome struct {
	ID       string `json:"id"`
	Customer string `json:"customer"`
	Version  string `json:"version"`
	Baseline string `json:"baseline"`
	Digest   string `json:"digest"`
	Result   string `json:"result"`
}

type Receipt struct {
	Outcome
	Signature []byte `json:"signature"`
}

func (v Verified) outcome(result string) Outcome {
	return Outcome{v.ID, v.Customer, v.Version, v.Baseline, v.Digest, result}
}
func (o Outcome) message() []byte {
	raw, _ := json.Marshal(o)
	return append([]byte("Pipewright/receipt/1\x00"), raw...)
}

func (v Verified) CheckReceipt(r Receipt) error {
	switch r.Result {
	case "installed", "failed", "restored", "unknown":
	default:
		return ErrInvalid
	}
	if r.Outcome != v.outcome(r.Result) || !digest.MatchString(r.Digest) || len(v.ReceiptKey) != 32 || !ed25519.Verify(v.ReceiptKey, r.message(), r.Signature) {
		return ErrInvalid
	}
	return nil
}

func (v Verified) sign(result string, key ed25519.PrivateKey) (Receipt, error) {
	if len(key) != ed25519.PrivateKeySize || !bytes.Equal(key.Public().(ed25519.PublicKey), v.ReceiptKey) {
		return Receipt{}, ErrKey
	}
	r := Receipt{Outcome: v.outcome(result)}
	r.Signature = ed25519.Sign(key, r.message())
	return r, v.CheckReceipt(r)
}
