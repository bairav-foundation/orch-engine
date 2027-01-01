// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Per-agent identity (spec.agentsOnly on a Model or Skill).
//
// Each agent has a Kubernetes ServiceAccount of its own. The kubelet puts a
// token for it in the agent's guard containers, one per Model and Skill, made
// out to that Model or Skill only, and replaces it every hour. The proxy in
// front of the Model or Skill checks the signature with the cluster's public
// keys. Nothing is shared, there's no secret to create or rotate, and the
// proxy never talks to the Kubernetes API: the operator hands it the public
// keys and who may call in one file, and updates that.

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	_ "crypto/sha256" // for crypto.SHA256
	_ "crypto/sha512" // for crypto.SHA384
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// IdentityHeader carries an agent's token from its guard to the proxy of a
// Model or Skill. A guard replaces what the agent sent; a proxy doesn't pass
// it on.
const IdentityHeader = "X-Bairav-Identity"

// AgentAccountPrefix starts the name of an agent's ServiceAccount. The
// operator uses the same one (operator/internal/controller/identity.go).
const AgentAccountPrefix = "bairav-agent-"

const (
	// maxIdentityLife: the operator asks for an hour. A token made to last
	// longer wasn't made for a guard.
	maxIdentityLife = 2 * time.Hour
	identityLeeway  = time.Minute // clocks differ
)

// callersFile is what the operator writes (ConfigMap key callers.json).
type callersFile struct {
	Issuer   string `json:"issuer"`
	Audience string `json:"audience"`
	// Namespaces whose agents may call: the Model's or Skill's own, and the
	// ones an AccessGrant names. Which agents in them is decided by who gets a
	// token for this audience: only the ones that reference it.
	Namespaces []string `json:"namespaces"`
	Suspended  []string `json:"suspended"` // "namespace/name", refused at once
	Keys       []jwk    `json:"keys"`
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n,omitempty"`
	E   string `json:"e,omitempty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
}

// Callers decides which agents may call a Model or Skill.
type Callers struct {
	path string
	now  func() time.Time

	mu     sync.Mutex
	stamp  string // size and time of the file last read
	file   callersFile
	keys   map[string]any // kid -> *rsa.PublicKey | *ecdsa.PublicKey
	logErr func(error)
}

// NewCallers reads the file, and reads it again whenever it changes.
func NewCallers(path string) (*Callers, error) {
	c := &Callers{path: path, now: time.Now, logErr: func(err error) { fmt.Fprintln(os.Stderr, "bairav dlp: callers:", err) }}
	if err := c.reload(); err != nil {
		return nil, fmt.Errorf("callers file %s: %w", path, err)
	}
	return c, nil
}

// reload reads the file when it changed. On an error the old list stays.
func (c *Callers) reload() error {
	st, err := os.Stat(c.path)
	if err != nil {
		return err
	}
	stamp := fmt.Sprint(st.Size(), st.ModTime().UnixNano())
	if stamp == c.stamp {
		return nil
	}
	b, err := os.ReadFile(c.path)
	if err != nil {
		return err
	}
	var f callersFile
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if f.Issuer == "" || f.Audience == "" {
		return errors.New("no issuer or audience")
	}
	keys := map[string]any{}
	for _, k := range f.Keys {
		if pub, err := k.public(); err == nil {
			keys[k.Kid] = pub
		}
	}
	if len(keys) == 0 {
		return errors.New("no usable key (RSA, or EC P-256 or P-384)")
	}
	c.stamp, c.file, c.keys = stamp, f, keys
	return nil
}

func (k jwk) public() (any, error) {
	num := func(s string) *big.Int {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
		if err != nil {
			return new(big.Int)
		}
		return new(big.Int).SetBytes(b)
	}
	switch k.Kty {
	case "RSA":
		n, e := num(k.N), num(k.E)
		if n.BitLen() < 2048 || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 {
			return nil, errors.New("bad RSA key")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		default:
			return nil, errors.New("unknown curve")
		}
		size := (curve.Params().BitSize + 7) / 8
		x, y := num(k.X), num(k.Y)
		if x.BitLen() > 8*size || y.BitLen() > 8*size {
			return nil, errors.New("bad EC key")
		}
		point := append([]byte{4}, x.FillBytes(make([]byte, size))...) // uncompressed: 4, x, y
		return ecdsa.ParseUncompressedPublicKey(curve, append(point, y.FillBytes(make([]byte, size))...))
	}
	return nil, errors.New("unknown key type")
}

// Agent checks a token and returns the agent it belongs to, "namespace/name".
// The error says what's wrong, for the log.
func (c *Callers) Agent(token string) (string, error) {
	c.mu.Lock()
	if err := c.reload(); err != nil {
		c.logErr(err) // carry on with the last good one
	}
	file, keys := c.file, c.keys
	c.mu.Unlock()

	if token == "" {
		return "", errors.New("no identity token")
	}
	if len(token) > 8<<10 {
		return "", errors.New("identity token too long")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("not a token")
	}
	var head struct{ Alg, Kid string }
	if err := decodePart(parts[0], &head); err != nil {
		return "", err
	}
	key, ok := keys[head.Kid]
	if !ok {
		return "", errors.New("signed with a key this cluster doesn't have")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("not a token")
	}
	if !signed(key, head.Alg, parts[0]+"."+parts[1], sig) {
		return "", errors.New("bad signature")
	}

	var cl struct {
		Iss string          `json:"iss"`
		Sub string          `json:"sub"`
		Aud json.RawMessage `json:"aud"`
		Exp float64         `json:"exp"`
		Nbf float64         `json:"nbf"`
		Iat float64         `json:"iat"`
	}
	if err := decodePart(parts[1], &cl); err != nil {
		return "", err
	}
	now, at := c.now(), func(s float64) time.Time { return time.Unix(int64(s), 0) }
	switch {
	case cl.Iss != file.Issuer:
		return "", errors.New("from another cluster")
	case !audienceHas(cl.Aud, file.Audience):
		return "", errors.New("made out to something else")
	case cl.Exp == 0 || now.After(at(cl.Exp).Add(identityLeeway)):
		return "", errors.New("expired")
	case now.Before(at(cl.Nbf).Add(-identityLeeway)):
		return "", errors.New("not valid yet")
	case cl.Iat == 0 || at(cl.Exp).Sub(at(cl.Iat)) > maxIdentityLife:
		return "", errors.New("valid for too long to be a guard's token")
	}
	// system:serviceaccount:NAMESPACE:bairav-agent-NAME
	sub := strings.Split(cl.Sub, ":")
	if len(sub) != 4 || sub[0] != "system" || sub[1] != "serviceaccount" || !strings.HasPrefix(sub[3], AgentAccountPrefix) {
		return "", errors.New("not an agent")
	}
	agent := sub[2] + "/" + strings.TrimPrefix(sub[3], AgentAccountPrefix)
	if !slices.Contains(file.Namespaces, sub[2]) {
		return agent, fmt.Errorf("no AccessGrant for namespace %s", sub[2])
	}
	if slices.Contains(file.Suspended, agent) {
		return agent, errors.New("the agent is suspended")
	}
	return agent, nil
}

func decodePart(s string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, into) != nil {
		return errors.New("not a token")
	}
	return nil
}

// signed checks the signature. The key decides which algorithms are possible,
// never the token: "none" or HMAC with a public key as the secret can't match.
func signed(key any, alg, text string, sig []byte) bool {
	sum := func(h crypto.Hash) []byte { d := h.New(); _, _ = d.Write([]byte(text)); return d.Sum(nil) }
	switch k := key.(type) {
	case *rsa.PublicKey:
		return alg == "RS256" && rsa.VerifyPKCS1v15(k, crypto.SHA256, sum(crypto.SHA256), sig) == nil
	case *ecdsa.PublicKey:
		h, want, size := crypto.SHA256, "ES256", 32
		if k.Curve == elliptic.P384() {
			h, want, size = crypto.SHA384, "ES384", 48
		}
		return alg == want && len(sig) == 2*size &&
			ecdsa.Verify(k, sum(h), new(big.Int).SetBytes(sig[:size]), new(big.Int).SetBytes(sig[size:]))
	}
	return false
}

// audienceHas: "aud" is a string or a list of them.
func audienceHas(raw json.RawMessage, want string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == want
	}
	var many []string
	return json.Unmarshal(raw, &many) == nil && slices.Contains(many, want)
}

// IdentityFile is a guard's own token. The kubelet replaces it, so it's read
// for every request; it's a small file in memory.
type IdentityFile string

// Token returns the current token, or "" (and the call is refused at the
// other end) when it can't be read.
func (f IdentityFile) Token() string {
	if f == "" {
		return ""
	}
	b, err := os.ReadFile(string(f))
	if err != nil {
		fmt.Fprintln(os.Stderr, "bairav dlp: identity token:", err)
		return ""
	}
	return strings.TrimSpace(string(b))
}
