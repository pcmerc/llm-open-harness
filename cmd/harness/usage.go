package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
)

// usageCmd prints the admin usage report: tokens and estimated cost by
// user, model, day or source.
func usageCmd(cl *client, args []string) error {
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	from := fs.String("from", "", "first day, YYYY-MM-DD (default: 29 days before -to)")
	to := fs.String("to", "", "last day, YYYY-MM-DD (default: today, UTC)")
	by := fs.String("by", "user", "group by user, model, day or source")
	source := fs.String("source", "", "chat, code or search (default: all)")
	user := fs.String("user", "", "only this user id")
	model := fs.String("model", "", "only this model alias")
	asCSV := fs.Bool("csv", false, "print CSV")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q := url.Values{"by": {*by}}
	for k, v := range map[string]string{"from": *from, "to": *to, "source": *source, "user": *user, "model": *model} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if *asCSV {
		q.Set("format", "csv")
		resp, err := cl.raw("GET", "/v1/admin/usage?"+q.Encode(), "", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return copyPlain(os.Stdout, resp.Body)
	}
	var rep struct {
		From, To, By, Currency string
		Priced                 bool
		Unpriced               []string `json:"unpriced_models"`
		Rows                   []usageLine
		Total                  usageLine
	}
	if err := cl.do("GET", "/v1/admin/usage?"+q.Encode(), nil, &rep); err != nil {
		return err
	}
	fmt.Printf("Usage %s to %s, by %s\n", rep.From, rep.To, rep.By)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	head := "%s\tREQUESTS\tINPUT\tOUTPUT\tCACHED\t"
	fmt.Fprintf(tw, head, "")
	if rep.Priced {
		fmt.Fprintf(tw, "COST (%s)\t", safeTerm(rep.Currency))
	}
	fmt.Fprintln(tw)
	line := func(x usageLine) {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t", safeTerm(x.Label), x.Requests, x.Input, x.Output, x.CacheRead)
		if rep.Priced {
			c := "-"
			if x.Cost != nil {
				prec := 2
				if *x.Cost < 1 {
					prec = 4
				}
				c = strconv.FormatFloat(*x.Cost, 'f', prec, 64)
				if x.CostPartial {
					c += "*"
				}
			}
			fmt.Fprintf(tw, "%s\t", c)
		}
		fmt.Fprintln(tw)
	}
	for _, x := range rep.Rows {
		line(x)
	}
	rep.Total.Label = "total"
	line(rep.Total)
	_ = tw.Flush()
	if rep.Priced && len(rep.Unpriced) > 0 {
		fmt.Printf("* no price set for: %s\n", safeTerm(strings.Join(rep.Unpriced, ", ")))
	}
	return nil
}

type usageLine struct {
	Label       string
	Requests    int64
	Input       int64    `json:"input_tokens"`
	Output      int64    `json:"output_tokens"`
	CacheRead   int64    `json:"cache_read_tokens"`
	Cost        *float64 `json:"cost"`
	CostPartial bool     `json:"cost_partial"`
}

// copyPlain copies text, dropping control characters other than tabs and
// line breaks so server data can't drive the terminal.
func copyPlain(w io.Writer, r io.Reader) error {
	bw := bufio.NewWriter(w)
	br := bufio.NewReader(r)
	for {
		b, err := br.ReadByte()
		if err == io.EOF {
			return bw.Flush()
		}
		if err != nil {
			return err
		}
		if b < 0x20 && b != '\n' && b != '\r' && b != '\t' || b == 0x7f {
			continue
		}
		_ = bw.WriteByte(b)
	}
}
