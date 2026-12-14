package docs

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// RTF is read as plain text: control words for paragraphs, tabs, table
// cells and special characters are turned into text, and destinations that
// hold no document text (fonts, colours, styles, pictures, objects, field
// instructions) are skipped. Embedded objects are never opened.

var rtfSkip = map[string]bool{
	"fonttbl": true, "colortbl": true, "stylesheet": true, "info": true, "pict": true, "object": true, "objdata": true,
	"themedata": true, "datastore": true, "latentstyles": true, "listtable": true, "listoverridetable": true,
	"rsidtbl": true, "generator": true, "xmlnstbl": true, "fldinst": true, "filetbl": true, "revtbl": true,
	"pgdsctbl": true, "colorschememapping": true, "mmathPr": true, "bkmkstart": true, "bkmkend": true,
	"datafield": true, "shppict": true, "nonshppict": true, "header": true, "footer": true, "headerl": true,
	"headerr": true, "headerf": true, "footerl": true, "footerr": true, "footerf": true, "xe": true, "tc": true,
	"private": true, "userprops": true, "docvar": true, "listtext": true, "pnseclvl": true, "sp": true, "sn": true, "sv": true,
}

var rtfChars = map[string]string{
	"par": "\n", "line": "\n", "sect": "\n", "page": "\n", "tab": "\t", "cell": "\t", "nestcell": "\t", "row": "\n",
	"nestrow": "\n", "emdash": "—", "endash": "–", "bullet": "•", "lquote": "‘", "rquote": "’", "ldblquote": "“",
	"rdblquote": "”", "emspace": " ", "enspace": " ", "qmspace": " ",
}

const maxRTFDepth = 512

func isRTF(b []byte) bool { return bytes.HasPrefix(b, []byte(`{\rtf`)) }

func rtfText(b []byte) (string, error) {
	if !isRTF(b) {
		return "", ErrNotDocument
	}
	type state struct {
		skip bool
		uc   int
	}
	stack := []state{{uc: 1}}
	var out strings.Builder
	var hex []byte // \'hh bytes waiting to be decoded together
	skipChars := 0 // characters to skip after \uN
	flush := func() {
		if len(hex) > 0 {
			out.WriteString(cp1252(hex))
			hex = hex[:0]
		}
	}
	emit := func(s string) {
		flush()
		if !stack[len(stack)-1].skip {
			out.WriteString(s)
		}
	}
	for i := 0; i < len(b) && out.Len() < MaxText; {
		c := b[i]
		top := &stack[len(stack)-1]
		switch c {
		case '{':
			flush()
			if len(stack) >= maxRTFDepth {
				return "", errors.New("this RTF file is nested too deeply to read")
			}
			stack = append(stack, *top)
			i++
			if i+1 < len(b) && b[i] == '\\' && b[i+1] == '*' { // an optional destination
				stack[len(stack)-1].skip = true
				i += 2
			}
			continue
		case '}':
			flush()
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			i++
			continue
		case '\r', '\n':
			i++
			continue
		case '\\':
		default:
			if skipChars > 0 {
				skipChars--
			} else if !top.skip {
				flush()
				out.WriteByte(c)
			}
			i++
			continue
		}
		// A control symbol or word.
		if i+1 >= len(b) {
			break
		}
		n := b[i+1]
		switch {
		case n == '\'': // \'hh
			if i+3 < len(b) {
				if v, err := strconv.ParseUint(string(b[i+2:i+4]), 16, 8); err == nil {
					if skipChars > 0 {
						skipChars--
					} else if !top.skip {
						hex = append(hex, byte(v))
					}
				}
			}
			i += 4
			continue
		case n == '\\' || n == '{' || n == '}':
			if skipChars > 0 {
				skipChars--
			} else {
				emit(string(n))
			}
			i += 2
			continue
		case n == '~':
			emit(" ")
			i += 2
			continue
		case n == '_':
			emit("-")
			i += 2
			continue
		case n == '\r' || n == '\n':
			emit("\n")
			i += 2
			continue
		case !(n >= 'a' && n <= 'z' || n >= 'A' && n <= 'Z'):
			i += 2 // other control symbols (\-, \:, \|) carry no text
			continue
		}
		j := i + 1
		for j < len(b) && j-i < 40 && (b[j] >= 'a' && b[j] <= 'z' || b[j] >= 'A' && b[j] <= 'Z') {
			j++
		}
		word := string(b[i+1 : j])
		k := j
		if k < len(b) && b[k] == '-' {
			k++
		}
		for k < len(b) && k-j < 12 && b[k] >= '0' && b[k] <= '9' {
			k++
		}
		param, hasParam := 0, k > j
		if hasParam {
			// RTF parameters are 32-bit at most; clamping keeps the
			// conversions and offsets below from overflowing.
			p, _ := strconv.ParseInt(string(b[j:k]), 10, 32)
			param = int(p)
		}
		if k < len(b) && b[k] == ' ' {
			k++ // the delimiting space belongs to the control word
		}
		i = k
		switch {
		case word == "bin": // binary data follows
			if hasParam && param > 0 {
				i += min(param, len(b)-i)
			}
		case word == "uc" && hasParam:
			top.uc = max(0, min(param, 10))
		case word == "u" && hasParam:
			// \uN is a signed 16-bit UTF-16 unit; anything outside that
			// range is malformed and becomes U+FFFD.
			if param < 0 {
				param += 65536
			}
			r := '\uFFFD'
			if param >= 0 && param <= 0xFFFF {
				r = rune(param)
			}
			emit(string(r))
			skipChars = top.uc
		case rtfSkip[word]:
			flush()
			top.skip = true
		default:
			if s, ok := rtfChars[word]; ok {
				emit(s)
			}
		}
	}
	flush()
	return out.String(), nil
}
