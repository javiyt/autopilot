package autopilot

import (
	"mime"
	"regexp"
	"strconv"
	"strings"
)

// Content processing (issue #52, AC-7).
//
// Fetched documents are processed MIME-aware, dependency-free (no new Go
// module dependency, no HTML parser):
//
//   - text/html: FetchedDocument.ExtractedText carries readable text derived
//     from the capped Text buffer (script/style/noscript/template blocks and
//     comments dropped, tags removed, a small entity set decoded). Raw Text
//     is retained unchanged.
//   - everything else (text/plain, application/json, text/markdown,
//     *+json/*markdown, binary): no extraction — the raw capped buffer is
//     the payload and MIMEType records the normalized media type.
//
// processFetchedContent is only ever called for 2xx responses (the fetcher
// gates on status before reading the body).

var (
	htmlScriptRe   = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	htmlStyleRe    = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	htmlNoscriptRe = regexp.MustCompile(`(?is)<noscript\b[^>]*>.*?</noscript\s*>`)
	htmlTemplateRe = regexp.MustCompile(`(?is)<template\b[^>]*>.*?</template\s*>`)
	htmlCommentRe  = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlTagRe      = regexp.MustCompile(`(?s)<[^>]+>`)
	htmlEntityRe   = regexp.MustCompile(`&(#?[A-Za-z0-9]+);`)
)

// namedHTMLEntities is the small deterministic named-entity set decoded by
// the extractor. Unknown entities are left as-is (never guessed).
var namedHTMLEntities = map[string]string{
	"amp":    "&",
	"lt":     "<",
	"gt":     ">",
	"quot":   "\"",
	"apos":   "'",
	"nbsp":   " ",
	"copy":   "©",
	"reg":    "®",
	"hellip": "…",
}

// processFetchedContent records the normalized MIME type on doc and, for
// text/html, fills ExtractedText from the capped Text buffer. Other content
// types pass through unchanged (no extraction, no decoding).
func processFetchedContent(doc *FetchedDocument) {
	if doc == nil {
		return
	}
	mediaType, _, err := mime.ParseMediaType(doc.ContentType)
	if err != nil || mediaType == "" {
		mediaType = strings.ToLower(strings.TrimSpace(doc.ContentType))
	}
	doc.MIMEType = mediaType
	if mediaType == "text/html" {
		doc.ExtractedText = extractReadableHTML(doc.Text)
	}
}

// extractReadableHTML turns HTML into readable text without a dependency
// parser: script/style/noscript/template blocks and comments are dropped,
// remaining tags become line breaks, a small entity set is decoded, and the
// result is collapsed to non-empty lines. The output is always bounded by
// the input length and deterministic.
func extractReadableHTML(html string) string {
	s := html
	s = htmlScriptRe.ReplaceAllString(s, " ")
	s = htmlStyleRe.ReplaceAllString(s, " ")
	s = htmlNoscriptRe.ReplaceAllString(s, " ")
	s = htmlTemplateRe.ReplaceAllString(s, " ")
	s = htmlCommentRe.ReplaceAllString(s, " ")
	s = htmlTagRe.ReplaceAllString(s, "\n")
	s = decodeHTMLEntities(s)

	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	out := b.String()
	// Boundedness guarantee: the extraction never grows the buffer.
	if max := len(html); len(out) > max {
		n := max
		for n > 0 && out[n-1]&0xC0 == 0x80 {
			n-- // do not cut inside a UTF-8 sequence
		}
		out = out[:n]
	}
	return out
}

// decodeHTMLEntities decodes the small deterministic entity set (named,
// decimal &#NNN; and hex &#xHH; references). Unknown or malformed entities
// are left as-is, so the transform is deterministic and total.
func decodeHTMLEntities(s string) string {
	return htmlEntityRe.ReplaceAllStringFunc(s, func(ent string) string {
		name := ent[1 : len(ent)-1] // strip & and ;
		if v, known := namedHTMLEntities[strings.ToLower(name)]; known {
			return v
		}
		if !strings.HasPrefix(name, "#") {
			return ent // unknown named entity: leave as-is
		}
		rest := name[1:]
		base := 10
		if strings.HasPrefix(rest, "x") || strings.HasPrefix(rest, "X") {
			rest = rest[1:]
			base = 16
		}
		code, err := strconv.ParseUint(rest, base, 32)
		if err != nil || code == 0 || code >= 0x110000 {
			return ent // malformed or out of range: leave as-is
		}
		return string(rune(code))
	})
}
