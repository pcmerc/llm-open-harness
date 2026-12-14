package docs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

func TestEPUB(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	add := func(name, body string) {
		w, _ := z.Create(name)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("w.Write: %v", err)
		}
	}
	add("mimetype", "application/epub+zip")
	add("META-INF/container.xml", `<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`)
	add("OEBPS/content.opf", `<package><manifest>
	  <item id="c2" href="ch2.xhtml" media-type="application/xhtml+xml"/>
	  <item id="c1" href="text/ch1.xhtml" media-type="application/xhtml+xml"/>
	  <item id="css" href="style.css" media-type="text/css"/>
	  <item id="evil" href="../../../etc/passwd" media-type="application/xhtml+xml"/>
	</manifest><spine><itemref idref="c1"/><itemref idref="c2"/><itemref idref="evil"/></spine></package>`)
	add("OEBPS/text/ch1.xhtml", `<html><body><h1>One</h1><p>It was a dark night.</p></body></html>`)
	add("OEBPS/ch2.xhtml", `<html><body><p>Chapter two.</p></body></html>`)
	z.Close()
	r, err := Extract(context.Background(), "book.epub", buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != "epub" || r.Pages != 2 || !strings.Contains(r.Text, "dark night") || strings.Index(r.Text, "dark night") > strings.Index(r.Text, "Chapter two") {
		t.Fatalf("%+v", r)
	}
}

func TestEmail(t *testing.T) {
	csv := base64.StdEncoding.EncodeToString([]byte("date,amount\n2026-11-02,12.50\n"))
	eml := "From: =?UTF-8?Q?Jos=C3=A9?= <jose@example.com>\r\nTo: ann@example.com\r\nSubject: November invoice\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n" +
		"--XX\r\nContent-Type: multipart/alternative; boundary=YY\r\n\r\n" +
		"--YY\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nHi Ann, the invoice is attached =E2=80=94 thanks.\r\n" +
		"--YY\r\nContent-Type: text/html\r\n\r\n<p>Hi Ann (html)</p>\r\n--YY--\r\n" +
		"--XX\r\nContent-Type: text/csv; name=\"nov.csv\"\r\nContent-Disposition: attachment; filename=\"nov.csv\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + csv + "\r\n" +
		"--XX\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"tool.exe\"\r\n\r\nMZ...\r\n--XX--\r\n"
	r, err := Extract(context.Background(), "mail.eml", []byte(eml))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"From: José <jose@example.com>", "Subject: November invoice", "invoice is attached — thanks", "Attachment: nov.csv", "2026-11-02,12.50", "not read): tool.exe"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("missing %q in:\n%s", want, r.Text)
		}
	}
	if strings.Contains(r.Text, "(html)") {
		t.Error("used the HTML part when there's plain text")
	}
}

func TestLooseScan(t *testing.T) {
	if _, err := Extract(context.Background(), "x.png", []byte("\x89PNG")); err != ErrNotDocument {
		t.Fatalf("a picture: %v", err)
	}
	if ReaderKinds["jpeg"] != "jpg" || ReaderKinds["tif"] != "tiff" {
		t.Fatal("reader kinds")
	}
}

func TestEmptyPagesKeepTheirPlace(t *testing.T) {
	for _, f := range []string{"scanned.pdf", "scanfirst.pdf"} {
		data, err := os.ReadFile("testdata/" + f)
		if err != nil {
			t.Fatal(err)
		}
		r, err := ExtractLoose(t.Context(), f, data)
		if err != nil || r.Pages != 2 {
			t.Fatalf("%s: %+v %v", f, r, err)
		}
		want := 2
		if f == "scanfirst.pdf" {
			want = 1
		}
		if e := EmptyPages(r); len(e) != 1 || e[0] != want {
			t.Fatalf("%s: empty pages %v in %q", f, e, r.Text)
		}
		// The built-in reader too.
		pages, err := readPDF(data)
		if err != nil || len(pages) != 2 {
			t.Fatalf("%s built-in: %q %v", f, pages, err)
		}
	}
}
