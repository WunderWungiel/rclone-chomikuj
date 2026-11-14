// Package api contains the request signing and wire types for the
// Chomikuj mobile API.
package api

import (
	"crypto/md5"
	"encoding/hex"
)

// secret is the fixed suffix mixed into every request signature.
const secret = "wzrwYua$.DSe8suk!`'2"

// Sign returns the value of the Token header for a request.
//
// pathAndQuery must be exactly the request URI sent on the wire (starting
// with "/") and body the exact bytes of the request body (may be empty).
// The signature is md5hex((pathAndQuery + body + secret)[1:]).
func Sign(pathAndQuery string, body []byte) string {
	s := make([]byte, 0, len(pathAndQuery)+len(body)+len(secret))
	s = append(s, pathAndQuery...)
	s = append(s, body...)
	s = append(s, secret...)
	sum := md5.Sum(s[1:])
	return hex.EncodeToString(sum[:])
}
