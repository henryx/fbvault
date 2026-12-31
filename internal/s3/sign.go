package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	algorithm  = "AWS4-HMAC-SHA256"
	timeFormat = "20060102T150405Z"
)

// sign adds to a request its signature, version 4 of those of AWS.
func (c *Client) sign(request *http.Request, body []byte, now time.Time) {
	now = now.UTC()
	bodySum := hexSum(body)
	request.Header.Set("X-Amz-Date", now.Format(timeFormat))
	request.Header.Set("X-Amz-Content-Sha256", bodySum)

	signed := map[string]string{"host": request.URL.Host}
	for name, values := range request.Header {
		signed[strings.ToLower(name)] = strings.TrimSpace(strings.Join(values, ","))
	}
	names := make([]string, 0, len(signed))
	for name := range signed {
		names = append(names, name)
	}
	slices.Sort(names)
	var headers strings.Builder
	for _, name := range names {
		headers.WriteString(name + ":" + signed[name] + "\n")
	}
	canonical := strings.Join([]string{
		request.Method, request.URL.EscapedPath(), request.URL.RawQuery, headers.String(), strings.Join(names, ";"), bodySum,
	}, "\n")

	day := now.Format("20060102")
	scope := day + "/" + c.cfg.Region + "/s3/aws4_request"
	text := strings.Join([]string{algorithm, now.Format(timeFormat), scope, hexSum([]byte(canonical))}, "\n")
	key := []byte("AWS4" + c.cfg.Secret)
	for _, part := range []string{day, c.cfg.Region, "s3", "aws4_request"} {
		key = mac(key, part)
	}
	request.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		algorithm, c.cfg.Key, scope, strings.Join(names, ";"), hex.EncodeToString(mac(key, text))))
}

func hexSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func mac(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(text))
	return h.Sum(nil)
}

// canonicalQuery returns the parameters of a query as the signature wants them.
func canonicalQuery(query url.Values) string {
	var parts []string
	for name, values := range query {
		for _, value := range values {
			parts = append(parts, escape(name, false)+"="+escape(value, false))
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, "&")
}

// escape escapes all but the characters that the signature wants as they are,
// and '/' if it is a path.
func escape(s string, path bool) string {
	var escaped strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '-', c == '.', c == '_', c == '~', c == '/' && path:
			escaped.WriteByte(c)
		default:
			fmt.Fprintf(&escaped, "%%%02X", c)
		}
	}
	return escaped.String()
}
