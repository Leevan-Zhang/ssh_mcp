package web

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

func randToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func todayStr() string { return time.Now().UTC().Format("2006-01-02") }

func urlQ(s string) string {
	out := ""
	for _, r := range s {
		if r > 127 || r == ' ' || r == '&' || r == '=' || r == '?' {
			for _, c := range []byte(string(r)) {
				out += "%" + hex.EncodeToString([]byte{c})
			}
		} else {
			out += string(r)
		}
	}
	return out
}
