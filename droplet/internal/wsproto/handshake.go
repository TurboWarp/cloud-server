package wsproto

import (
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
)

const acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func AcceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key))
	h.Write([]byte(acceptGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func IsUpgradeRequest(r *http.Request) bool {
	return headerHasToken(r.Header, "Upgrade", "websocket")
}

func CheckUpgrade(r *http.Request) (key string, status int, msg string) {
	if r.Method != http.MethodGet {
		return "", http.StatusMethodNotAllowed, "Invalid HTTP method"
	}
	if !headerHasToken(r.Header, "Upgrade", "websocket") {
		return "", http.StatusBadRequest, "Invalid Upgrade header"
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") {
		return "", http.StatusBadRequest, "Invalid Connection header"
	}
	key = r.Header.Get("Sec-WebSocket-Key")
	if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 16 {
		return "", http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header"
	}
	if v := r.Header.Get("Sec-WebSocket-Version"); v != "13" {
		return "", http.StatusUpgradeRequired, "Missing or invalid Sec-WebSocket-Version header"
	}
	return key, 0, ""
}

// server_no_context_takeover lets one compressed message be sent to every connection.
const DeflateResponse = "permessage-deflate; server_no_context_takeover; client_no_context_takeover"

func NegotiateDeflate(h http.Header) (response string, ok bool) {
	for _, v := range h.Values("Sec-WebSocket-Extensions") {
	offers:
		for offer := range strings.SplitSeq(v, ",") {
			first := true
			echoServerBits := false
			for param := range strings.SplitSeq(offer, ";") {
				param = strings.TrimSpace(param)
				if first {
					first = false
					if !strings.EqualFold(param, "permessage-deflate") {
						continue offers
					}
					continue
				}
				name, value, hasValue := strings.Cut(param, "=")
				name = strings.ToLower(strings.TrimSpace(name))
				value = strings.Trim(strings.TrimSpace(value), `"`)
				switch name {
				case "server_no_context_takeover", "client_no_context_takeover":
					if hasValue {
						continue offers
					}
				case "client_max_window_bits":
					// Any value is fine: we always inflate with a 32 KiB window.
					if hasValue {
						if bits, err := strconv.Atoi(value); err != nil || bits < 8 || bits > 15 {
							continue offers
						}
					}
				case "server_max_window_bits":
					// compress/flate can't shrink its window.
					bits, err := strconv.Atoi(value)
					if !hasValue || err != nil || bits != 15 {
						continue offers
					}
					echoServerBits = true
				default:
					continue offers
				}
			}
			if echoServerBits {
				return DeflateResponse + "; server_max_window_bits=15", true
			}
			return DeflateResponse, true
		}
	}
	return "", false
}

func FirstSubprotocol(h http.Header) string {
	v := h.Get("Sec-WebSocket-Protocol")
	if v == "" {
		return ""
	}
	first, _, _ := strings.Cut(v, ",")
	return strings.TrimSpace(first)
}
