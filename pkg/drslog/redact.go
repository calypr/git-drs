package drslog

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
)

const redacted = "[REDACTED]"

// Match credential field names in headers, OAuth bodies, and signed URLs.
const credentialKey = `(?:authorization|proxy[-_]authorization|cookie|set[-_]cookie|(?:x[-_](?:goog[-_])?)?(?:api[-_]?key|auth[-_]token)|(?:x[-_])?(?:access|refresh|id|session|security)[-_]?token|token|password|passwd|(?:api|client)[-_]?secret|secret|private[-_]?key|(?:client[-_]?)?assertion|signature|x[-_](?:goog|amz)[-_](?:signature|credential|security[-_]token)|awsaccesskeyid|googleaccessid|(?:aws[-_])?secret[-_]access[-_]key|access[-_]key|secret[-_]key)`

var (
	credentialField = regexp.MustCompile(`(?i)^` + credentialKey + `$`)
	credentialValue = regexp.MustCompile(`(?i)(\b` + credentialKey + `["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"?|'[^']*'?|\[[^\]\r\n]*\]?|(?:(?:Bearer|Basic)\s+)?[^&\s,"'\]}<>]+)`)
	authValue       = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[a-z0-9._~+/=-]+`)
	urlCredentials  = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/@\s"<>]+@`)
)

// RedactText masks credentials in diagnostic text.
func RedactText(value string) string {
	value = credentialValue.ReplaceAllStringFunc(value, func(match string) string {
		prefix := credentialValue.FindStringSubmatch(match)[1]
		value := match[len(prefix):]
		switch value[0] {
		case '"', '\'':
			return prefix + value[:1] + redacted + value[:1]
		case '[':
			return prefix + "[" + redacted + "]"
		default:
			return prefix + redacted
		}
	})
	value = authValue.ReplaceAllString(value, `${1} `+redacted)
	return urlCredentials.ReplaceAllString(value, `${1}`+redacted+`@`)
}

func replaceLogAttr(groups []string, attr slog.Attr) slog.Attr {
	if attr.Key == slog.SourceKey {
		return replaceSourceAttr(groups, attr)
	}
	if credentialField.MatchString(attr.Key) {
		attr.Value = slog.StringValue(redacted)
		return attr
	}
	if attr.Key == "error" || attr.Key == "source_error" {
		text := fmt.Sprint(attr.Value.Any())
		if prefix, _, found := strings.Cut(text, " body="); found {
			attr.Value = slog.StringValue(prefix)
		}
	}
	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(RedactText(attr.Value.String()))
	case slog.KindAny:
		if headers, ok := attr.Value.Any().(http.Header); ok {
			if _, noRedact := os.LookupEnv("GIT_DRS_DEBUG_NO_REDACT"); noRedact {
				return attr
			}
			headers = headers.Clone()
			for key, values := range headers {
				if credentialField.MatchString(key) {
					headers[key] = []string{redacted}
				} else {
					for i, value := range values {
						values[i] = RedactText(value)
					}
				}
			}
			attr.Value = slog.AnyValue(headers)
		} else {
			attr.Value = slog.StringValue(RedactText(fmt.Sprint(attr.Value.Any())))
		}
	}
	return attr
}
