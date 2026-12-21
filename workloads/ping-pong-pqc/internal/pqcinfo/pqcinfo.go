package pqcinfo

import (
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// PQCurvePreferences returns the post-quantum hybrid key exchange curves supported by Go 1.27+.
func PQCurvePreferences() []tls.CurveID {
	return []tls.CurveID{
		tls.X25519MLKEM768,
		tls.SecP256r1MLKEM768,
		tls.SecP384r1MLKEM1024,
	}
}

// DescribePublicKey returns a human-readable key type name for X.509 public keys.
func DescribePublicKey(pub any) string {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return fmt.Sprintf("ECDSA P-%d", k.Curve.Params().BitSize)
	case *rsa.PublicKey:
		return fmt.Sprintf("RSA-%d", k.N.BitLen())
	case *mldsa.PublicKey:
		return k.Parameters().String()
	default:
		return fmt.Sprintf("%T", pub)
	}
}

// SVIDInfo summarizes the cryptographic algorithms and wire size of an X.509 certificate chain.
type SVIDInfo struct {
	LeafKeyType string
	LeafSigAlg  string
	CAKeyType   string
	ChainCerts  int
	ChainBytes  int
	NotAfter    time.Time
}

// InspectCertChain extracts key types, signature algorithms, and total DER byte length from a certificate chain.
func InspectCertChain(certs []*x509.Certificate) SVIDInfo {
	info := SVIDInfo{
		ChainCerts: len(certs),
	}
	if len(certs) == 0 {
		return info
	}
	for _, c := range certs {
		info.ChainBytes += len(c.Raw)
	}
	leaf := certs[0]
	info.LeafKeyType = DescribePublicKey(leaf.PublicKey)
	info.LeafSigAlg = leaf.SignatureAlgorithm.String()
	info.NotAfter = leaf.NotAfter
	caCert := certs[len(certs)-1]
	info.CAKeyType = DescribePublicKey(caCert.PublicKey)
	return info
}

// JWTInfo summarizes the JOSE header and size characteristics of a compact JWS token.
type JWTInfo struct {
	Alg             string
	Kid             string
	TokenBytes      int
	AuthHeaderBytes int
	SigB64Chars     int
	SigRawBytes     int
}

// DecodeJWTMetadata parses the unverified JOSE header and signature segment sizes from a compact JWT.
func DecodeJWTMetadata(token string) (JWTInfo, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return JWTInfo{}, fmt.Errorf("expected 3 JWS parts, got %d", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return JWTInfo{}, fmt.Errorf("decode header: %w", err)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return JWTInfo{}, fmt.Errorf("decode signature: %w", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return JWTInfo{}, fmt.Errorf("unmarshal header: %w", err)
	}
	return JWTInfo{
		Alg:             hdr.Alg,
		Kid:             hdr.Kid,
		TokenBytes:      len(token),
		AuthHeaderBytes: len("Authorization: Bearer ") + len(token),
		SigB64Chars:     len(parts[2]),
		SigRawBytes:     len(sigBytes),
	}, nil
}

// EstimateRequestHeaderBytes approximates the HTTP/1.1 wire header block size in bytes
// so callers can enforce an exact reverse-proxy-style header limit without Go's +4096 http.Server slop.
func EstimateRequestHeaderBytes(r *http.Request) int {
	total := len(r.Method) + 1 + len(r.RequestURI) + len(" HTTP/1.1\r\n")
	if r.Host != "" {
		total += len("Host: ") + len(r.Host) + 2
	}
	for name, vals := range r.Header {
		for _, v := range vals {
			total += len(name) + len(": ") + len(v) + 2
		}
	}
	return total + 2
}
