package amazon

import (
	"bytes"
	"net/url"
	"testing"
)

// FuzzParseReturnHistory feeds arbitrary HTML bytes into return-history,
// refund-issued-date, and sign-in detection parsers.
func FuzzParseReturnHistory(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte(returnHistoryFixture))
	f.Add([]byte(`<div class="a-box-group a-spacing-extra-large">ORDER # 112-1111111-2222222 RETURN CREATED Jun 29, 2026 REFUND TOTAL $12.34 RMA ID : D1RRMA <h4>Issued</h4><a href="/gp/product/B0123">Item</a><a href="http://[::1">View return/refund status</a></div>`))
	f.Add([]byte(`<div>$11.36 refund issued on Jul 3, 2026</div>`))
	f.Add([]byte(`<html><title>Amazon Sign-In</title><input name="ap_email"><input name="ap_password"></html>`))
	f.Add([]byte(`<div class="a-box-group a-spacing-extra-large"><div class="a-fixed-left-grid-col a-col-right"><a href="/gp/product/B0X">X</a><span>$9,999,999.99</span></div></div>`))

	base, err := url.Parse(amazonReturnHistoryURL)
	if err != nil {
		f.Fatalf("parse base URL: %v", err)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		records, err := parseReturnHistory(bytes.NewReader(data), base)
		if err == nil {
			for i, rec := range records {
				if rec.OrderID == "" {
					t.Fatalf("record[%d] has empty OrderID", i)
				}
				if rec.CreatedAt.IsZero() {
					t.Fatalf("record[%d] has zero CreatedAt", i)
				}
				if len(rec.Items) == 0 {
					t.Fatalf("record[%d] has no items", i)
				}
			}
		}
		_, _ = parseReturnHistory(bytes.NewReader(data), nil)
		_, _ = parseRefundIssuedAt(data, 11.36)
		_ = isReturnSignInPage(base, data)
	})
}
