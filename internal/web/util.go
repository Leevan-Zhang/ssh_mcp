package web

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

func randToken() string {
	b := make([]byte, csrfTokenLength)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func todayStr() string { return time.Now().Local().Format("2006-01-02") }

// fmtTime renders a stored UTC RFC3339 timestamp in local time, or a dash when
// the agent has never been seen (the columns default to empty for old rows).
func fmtTime(s string) string {
	if s == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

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
