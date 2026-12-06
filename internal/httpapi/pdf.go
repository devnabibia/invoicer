package httpapi

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/example/invoicer/internal/domain"
)

// invoicePDF renders a dependency-free, printable invoice PDF. Text is encoded
// with the built-in Helvetica/WinAnsi font; unsupported glyphs are replaced.
func invoicePDF(inv domain.Invoice, payments []domain.Payment, business string) []byte {
	lines := []string{
		strings.ToUpper(business),
		"INVOICE " + inv.Number,
		"Issue date: " + inv.IssueDate + "    Due date: " + inv.DueDate,
		"",
		"BILL TO: " + inv.Customer.Name,
		"Phone: " + valueOrDash(inv.Customer.Phone) + "    Email: " + valueOrDash(inv.Customer.Email),
		"",
		"DESCRIPTION                         QTY       UNIT PRICE          AMOUNT",
		strings.Repeat("-", 76),
	}
	for _, item := range inv.Items {
		desc := item.Description
		if len(desc) > 32 {
			desc = desc[:29] + "..."
		}
		lines = append(lines, fmt.Sprintf("%-34s %5d %14s %16s", desc, item.Quantity,
			pdfMoney(item.UnitPriceMinor, inv.Currency), pdfMoney(item.Quantity*item.UnitPriceMinor, inv.Currency)))
	}
	lines = append(lines, strings.Repeat("-", 76),
		"TOTAL: "+pdfMoney(inv.TotalMinor, inv.Currency),
		"PAID: "+pdfMoney(inv.PaidMinor, inv.Currency),
		"BALANCE DUE: "+pdfMoney(inv.BalanceMinor(), inv.Currency),
		"STATUS: "+strings.ToUpper(strings.ReplaceAll(string(inv.Status), "_", " ")),
	)
	if inv.Notes != "" {
		lines = append(lines, "", "NOTES:")
		lines = append(lines, wrapPDF(inv.Notes, 76)...)
	}
	if len(payments) > 0 {
		lines = append(lines, "", "PAYMENT HISTORY")
		for _, p := range payments {
			lines = append(lines, fmt.Sprintf("%s  %-10s  %-12s  %s", p.ReceivedAt.Format("2006-01-02 15:04"),
				strings.ToUpper(p.Method), valueOrDash(p.Reference), pdfMoney(p.AmountMinor, inv.Currency)))
		}
	}
	lines = append(lines, "", "Thank you for your business.")
	return buildTextPDF(lines)
}

func valueOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func pdfMoney(minor int64, currency string) string {
	return fmt.Sprintf("%s %s.%02d", currency, strconv.FormatInt(minor/100, 10), absPDF(minor%100))
}

func absPDF(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func wrapPDF(s string, width int) []string {
	words := strings.Fields(s)
	var out []string
	line := ""
	for _, word := range words {
		if line != "" && len(line)+1+len(word) > width {
			out = append(out, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		out = append(out, line)
	}
	return out
}

func pdfEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r > 126 || (r < 32 && r != '\t') || !unicode.IsPrint(r) {
			r = '?'
		}
		switch r {
		case '(', ')', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func buildTextPDF(lines []string) []byte {
	const perPage = 48
	pages := (len(lines) + perPage - 1) / perPage
	if pages == 0 {
		pages = 1
	}
	objects := make([]string, 0, 3+pages*2)
	objects = append(objects, "<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, pages)
	for i := 0; i < pages; i++ {
		kids[i] = fmt.Sprintf("%d 0 R", 5+i*2)
	}
	objects = append(objects, "<< /Type /Pages /Kids ["+strings.Join(kids, " ")+"] /Count "+strconv.Itoa(pages)+" >>")
	objects = append(objects, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	for page := 0; page < pages; page++ {
		start, end := page*perPage, (page+1)*perPage
		if end > len(lines) {
			end = len(lines)
		}
		var stream strings.Builder
		stream.WriteString("BT\n/F1 9 Tf\n48 794 Td\n")
		for idx, line := range lines[start:end] {
			size := 9
			if idx == 0 && page == 0 {
				size = 15
			}
			if strings.HasPrefix(line, "TOTAL:") || strings.HasPrefix(line, "BALANCE DUE:") {
				size = 11
			}
			stream.WriteString(fmt.Sprintf("/F1 %d Tf\n(%s) Tj\n0 -15 Td\n", size, pdfEscape(line)))
		}
		stream.WriteString("ET")
		content := stream.String()
		objects = append(objects, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", 4+page*2))
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i < len(offsets); i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return out.Bytes()
}
