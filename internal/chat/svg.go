package chat

import (
	"encoding/xml"
	"io"
	"strings"
)

// SanitizeSVG keeps only drawing elements and attributes of an SVG: no
// scripts, event handlers, foreign content, external references or CSS
// that loads anything. The UI never shows SVG as markup (only as an image,
// where browsers run nothing); this cleans the file users download, which
// a browser opening it directly would otherwise run.
func SanitizeSVG(src string) (string, error) {
	d := xml.NewDecoder(strings.NewReader(src))
	d.Strict = true
	var b strings.Builder
	skip := 0        // depth inside a dropped element
	inStyle := false // inside an allowed <style>
	var style strings.Builder
	for {
		t, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", bad("svg isn't valid XML: %v", err)
		}
		switch t := t.(type) {
		case xml.StartElement:
			if skip > 0 || !svgElements[t.Name.Local] || (t.Name.Space != "" && t.Name.Space != "svg") {
				skip++
				continue
			}
			b.WriteByte('<')
			b.WriteString(qname(t.Name))
			for _, a := range t.Attr {
				if safeSVGAttr(a) {
					b.WriteByte(' ')
					b.WriteString(qname(a.Name))
					b.WriteString(`="`)
					b.WriteString(escAttr(a.Value))
					b.WriteByte('"')
				}
			}
			b.WriteByte('>')
			if t.Name.Local == "style" {
				inStyle = true
				style.Reset()
			}
		case xml.EndElement:
			if skip > 0 {
				skip--
				continue
			}
			if inStyle && t.Name.Local == "style" {
				if css := style.String(); safeCSS(css) {
					xml.EscapeText(&b, []byte(css)) //nolint:errcheck // strings.Builder doesn't fail
				}
				inStyle = false
			}
			b.WriteString("</" + qname(t.Name) + ">")
		case xml.CharData:
			if skip > 0 {
				continue
			}
			if inStyle {
				style.Write(t)
				continue
			}
			xml.EscapeText(&b, t) //nolint:errcheck
		case xml.Directive:
			return "", bad("svg can't have a DOCTYPE")
		}
		// Comments and processing instructions are dropped.
	}
	out := b.String()
	if !strings.HasPrefix(out, "<svg") {
		return "", bad("svg content must start with an <svg> element")
	}
	return out, nil
}

var svgElements = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`svg g defs symbol use title desc style path rect circle ellipse line polyline polygon
		text tspan textPath linearGradient radialGradient stop pattern clipPath mask marker switch view
		filter feBlend feColorMatrix feComponentTransfer feComposite feConvolveMatrix feDiffuseLighting
		feDisplacementMap feDistantLight feDropShadow feFlood feFuncA feFuncB feFuncG feFuncR feGaussianBlur
		feMerge feMergeNode feMorphology feOffset fePointLight feSpecularLighting feSpotLight feTile feTurbulence`) {
		svgElements[n] = true
	}
}

func qname(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

func safeSVGAttr(a xml.Attr) bool {
	name := strings.ToLower(a.Name.Local)
	v := strings.ToLower(strings.Join(strings.Fields(a.Value), ""))
	switch {
	case strings.HasPrefix(name, "on"):
		return false
	case a.Name.Space != "" && a.Name.Space != "xlink" && a.Name.Space != "xmlns" && a.Name.Space != "xml":
		return false
	case name == "href":
		return strings.HasPrefix(v, "#")
	case name == "style":
		return safeCSS(a.Value)
	case strings.Contains(v, "javascript:"), strings.Contains(v, "data:"), strings.Contains(v, "vbscript:"):
		return false
	case strings.Contains(v, "url("):
		return safeCSS(a.Value)
	}
	return true
}

// safeCSS allows CSS that refers only to the document itself.
func safeCSS(css string) bool {
	c := strings.ToLower(strings.Join(strings.Fields(css), ""))
	if strings.Contains(c, "@import") || strings.Contains(c, "expression(") || strings.Contains(c, "javascript:") ||
		strings.Contains(c, "behavior:") || strings.Contains(c, "-moz-binding") || strings.Contains(c, `\`) {
		return false
	}
	for rest := c; ; {
		i := strings.Index(rest, "url(")
		if i < 0 {
			return true
		}
		rest = strings.TrimLeft(rest[i+4:], `'"`)
		if !strings.HasPrefix(rest, "#") {
			return false
		}
	}
}

func escAttr(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\n", "&#10;", "\r", "&#13;", "\t", "&#9;").Replace(s)
}
