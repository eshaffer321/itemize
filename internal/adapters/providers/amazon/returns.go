package amazon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	amazongo "github.com/eshaffer321/amazon-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmretry"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

const (
	amazonReturnHistoryURL = "https://www.amazon.com/spr/returns/history"
	amazonReturnUserAgent  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	defaultReturnRateLimit = time.Second
)

var (
	returnOrderIDPattern = regexp.MustCompile(`\bORDER\s*#\s*(\d{3}-\d{7}-\d{7})\b`)
	returnRMAIDPattern   = regexp.MustCompile(`\bRMA\s+ID\s*:\s*([A-Za-z0-9]+RRMA)\b`)
	returnCreatedPattern = regexp.MustCompile(`\bRETURN\s+CREATED\s+([A-Z][a-z]{2}\s+\d{1,2},\s+\d{4})\b`)
	refundTotalPattern   = regexp.MustCompile(`\bREFUND\s+TOTAL\s+\$([\d,]+\.\d{2})\b`)
	refundIssuedPattern  = regexp.MustCompile(`(?i)\$([\d,]+\.\d{2})\s+refund issued on\s+([A-Z][a-z]{2}\s+\d{1,2},\s+\d{4})`)
	returnPricePattern   = regexp.MustCompile(`\$([\d,]+\.\d{2})`)
	returnASINPattern    = regexp.MustCompile(`/gp/product/([A-Z0-9]+)`)
)

// ReturnRecord is one return event reported by Amazon's Return Center.
// RefundAmount is authoritative only when HasRefundTotal is true. It is the
// total across every payment method; RefundTenders, when known, says how much
// of it went back to a bank card.
type ReturnRecord struct {
	OrderID        string         `json:"order_id"`
	RMAID          string         `json:"rma_id,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	RefundAmount   float64        `json:"refund_amount,omitempty"`
	HasRefundTotal bool           `json:"has_refund_total"`
	RefundIssuedAt *time.Time     `json:"refund_issued_at,omitempty"`
	Status         string         `json:"status"`
	Items          []ReturnedItem `json:"items"`
	RefundTenders  []RefundTender `json:"refund_tenders,omitempty"`
	statusURL      string
}

// RefundTender is the part of a refund Amazon credited to one payment method.
// Last4 is empty for points, gift-card balance, and other non-bank tenders.
type RefundTender struct {
	Date        time.Time `json:"date"`
	Amount      float64   `json:"amount"`
	Last4       string    `json:"last4,omitempty"`
	Description string    `json:"description,omitempty"`
}

// BankRefundAmount is the credit expected in the bank feed. Points and
// gift-card refunds never reach the bank, so when the tender breakdown is known
// only its card rows count; otherwise the Return Center total is assumed to
// have gone to a card.
func (r ReturnRecord) BankRefundAmount() float64 {
	if len(r.RefundTenders) == 0 {
		return r.RefundAmount
	}
	cents := 0.0
	for _, tender := range r.RefundTenders {
		if tender.Last4 != "" {
			cents += math.Round(tender.Amount * 100)
		}
	}
	return cents / 100
}

// ReturnedItem identifies an item included in an Amazon return event.
type ReturnedItem struct {
	ASIN  string  `json:"asin"`
	Name  string  `json:"name"`
	Price float64 `json:"price"`
}

// RefundOrder adapts one authoritative Amazon return record to the generic
// order interface used by categorization and matching.
type RefundOrder struct {
	record ReturnRecord
}

// NewRefundOrder creates a read-only order view for a return record.
func NewRefundOrder(record ReturnRecord) *RefundOrder {
	return &RefundOrder{record: record}
}

func (o *RefundOrder) GetID() string { return "amazon-refund:" + o.record.RMAID }
func (o *RefundOrder) GetDate() time.Time {
	if o.record.RefundIssuedAt != nil {
		return *o.record.RefundIssuedAt
	}
	return o.record.CreatedAt
}
func (o *RefundOrder) GetTotal() float64       { return -o.record.BankRefundAmount() }
func (o *RefundOrder) GetSubtotal() float64    { return o.record.BankRefundAmount() }
func (o *RefundOrder) GetTax() float64         { return 0 }
func (o *RefundOrder) GetTip() float64         { return 0 }
func (o *RefundOrder) GetFees() float64        { return 0 }
func (o *RefundOrder) GetProviderName() string { return "Amazon" }
func (o *RefundOrder) GetRawData() interface{} { return o.record }
func (o *RefundOrder) Record() ReturnRecord    { return o.record }

// GetOrderReference returns a clickable Amazon order details URL for the
// underlying order associated with this return.
func (o *RefundOrder) GetOrderReference() string {
	if o == nil {
		return ""
	}
	id := strings.TrimSpace(o.record.OrderID)
	if id == "" {
		return ""
	}
	return fmt.Sprintf("https://www.amazon.com/gp/css/order-details?orderID=%s", url.QueryEscape(id))
}

var _ providers.OrderReferenceProvider = (*RefundOrder)(nil)

func (o *RefundOrder) GetItems() []providers.OrderItem {
	items := make([]providers.OrderItem, 0, len(o.record.Items))
	for _, item := range o.record.Items {
		price := item.Price
		if len(o.record.Items) == 1 && o.record.HasRefundTotal {
			price = o.record.BankRefundAmount()
		}
		items = append(items, refundOrderItem{item: item, price: price})
	}
	return items
}

type refundOrderItem struct {
	item  ReturnedItem
	price float64
}

func (i refundOrderItem) GetName() string       { return i.item.Name }
func (i refundOrderItem) GetPrice() float64     { return i.price }
func (i refundOrderItem) GetQuantity() float64  { return 1 }
func (i refundOrderItem) GetUnitPrice() float64 { return i.price }
func (i refundOrderItem) GetSKU() string        { return i.item.ASIN }
func (i refundOrderItem) GetCategory() string   { return "" }

type returnHistoryClient struct {
	httpClient  *http.Client
	cookieFile  string
	historyURL  string
	rateLimit   time.Duration
	fingerprint *amazongo.BrowserFingerprint
}

func newReturnHistoryClient(cookieFile string, fingerprints ...*amazongo.BrowserFingerprint) *returnHistoryClient {
	var fingerprint *amazongo.BrowserFingerprint
	if len(fingerprints) > 0 && fingerprints[0] != nil {
		copied := *fingerprints[0]
		fingerprint = &copied
	}
	return &returnHistoryClient{
		httpClient:  wrapReturnHTTPClient(&http.Client{Timeout: 30 * time.Second}),
		cookieFile:  cookieFile,
		historyURL:  amazonReturnHistoryURL,
		rateLimit:   defaultReturnRateLimit,
		fingerprint: fingerprint,
	}
}

func wrapReturnHTTPClient(base *http.Client) *http.Client {
	var copied http.Client
	if base != nil {
		copied = *base
	} else {
		copied.Timeout = 30 * time.Second
	}
	origCheck := copied.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkAmazonReturnRedirect(req); err != nil {
			return err
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		return nil
	}
	return httpsec.WrapSafeClient(&copied, 30*time.Second, "Amazon", false)
}

func checkAmazonReturnRedirect(req *http.Request) error {
	if req == nil || req.URL == nil {
		return nil
	}
	if !isAllowedAmazonReturnURL(req.URL) {
		return fmt.Errorf("refusing to redirect Amazon return request to non-Amazon host")
	}
	path := strings.ToLower(req.URL.Path)
	switch {
	case strings.Contains(path, "/ap/signin"),
		strings.Contains(path, "/ap/mfa"),
		strings.Contains(path, "/ap/cvf/"),
		strings.HasSuffix(path, "/ap/cvf"):
		return fmt.Errorf("amazon return-center redirected to sign-in or verification page (%s): %w", req.URL.Path, amazongo.ErrSignInRequired)
	case strings.Contains(path, "/errors/validatecaptcha"):
		return fmt.Errorf("amazon return-center redirected to captcha page (%s): %w", req.URL.Path, amazongo.ErrBlocked)
	default:
		return nil
	}
}

// FetchReturns reads Amazon's Return Center without mutating the saved cookie file.
func (p *Provider) FetchReturns(ctx context.Context) ([]ReturnRecord, error) {
	cookieFile, err := p.resolvedCookieFile()
	if err != nil {
		return nil, err
	}
	fingerprint, err := p.resolveBrowserFingerprint(cookieFile)
	if err != nil {
		return nil, err
	}
	client := newReturnHistoryClient(cookieFile, fingerprint)
	client.rateLimit = p.rateLimit
	returns, err := client.Fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch Amazon returns: %w", err)
	}
	if err := p.attachRefundTenders(ctx, returns); err != nil {
		return nil, err
	}
	return returns, nil
}

// attachRefundTenders records how each issued refund was divided between
// payment methods. The Return Center reports only a refund total; the order's
// payment transactions list the per-tender credits. A return is left without a
// breakdown whenever its refund rows cannot be identified with certainty.
// Fatal session, block, or cancellation errors abort immediately.
func (p *Provider) attachRefundTenders(ctx context.Context, returns []ReturnRecord) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	byOrder := make(map[string][]int)
	orderIDs := make([]string, 0)
	for i := range returns {
		if !returns[i].HasRefundTotal || returns[i].RefundIssuedAt == nil || returns[i].OrderID == "" {
			continue
		}
		if _, seen := byOrder[returns[i].OrderID]; !seen {
			orderIDs = append(orderIDs, returns[i].OrderID)
		}
		byOrder[returns[i].OrderID] = append(byOrder[returns[i].OrderID], i)
	}
	if len(orderIDs) == 0 {
		return nil
	}
	client, err := p.getClient()
	if err != nil {
		if ctxErr := contextErr(ctx); ctxErr != nil {
			return ctxErr
		}
		p.logger.Warn("refund tender breakdown unavailable", slog.String("error", err.Error()))
		return nil
	}

	for _, orderID := range orderIDs {
		if err := contextErr(ctx); err != nil {
			return err
		}
		transactions, err := client.FetchTransactions(ctx, orderID)
		if err != nil {
			if fatalErr := p.fatalFetchError(ctx, err); fatalErr != nil {
				return fatalErr
			}
			p.logger.Warn("failed to fetch Amazon refund transactions",
				slog.String("order_id", orderID),
				slog.String("error", err.Error()))
			continue
		}
		if err := contextErr(ctx); err != nil {
			return err
		}
		tenders := make([]RefundTender, 0)
		for _, tx := range transactions {
			if tx == nil || !tx.IsRefund || tx.Amount <= 0 {
				continue
			}
			tenders = append(tenders, RefundTender{Date: tx.Date, Amount: tx.Amount, Last4: tx.LastFour, Description: tx.PaymentMethod})
		}
		if len(tenders) == 0 {
			continue
		}

		indexes := byOrder[orderID]
		for _, i := range indexes {
			issuedDay := returns[i].RefundIssuedAt.Format("2006-01-02")
			onlyReturnThatDay := true
			for _, other := range indexes {
				if other != i && returns[other].RefundIssuedAt.Format("2006-01-02") == issuedDay {
					onlyReturnThatDay = false
				}
			}
			sameDay := make([]RefundTender, 0, len(tenders))
			for _, tender := range tenders {
				if tender.Date.Format("2006-01-02") == issuedDay {
					sameDay = append(sameDay, tender)
				}
			}
			switch {
			case onlyReturnThatDay && tendersTotal(sameDay, returns[i].RefundAmount):
				returns[i].RefundTenders = sameDay
			case len(indexes) == 1 && tendersTotal(tenders, returns[i].RefundAmount):
				// Amazon may date the payment credit a day off the Return
				// Center's issued date; with one return there is no ambiguity.
				returns[i].RefundTenders = tenders
			default:
				p.logger.Debug("Amazon refund rows do not identify this return's tenders",
					slog.String("order_id", orderID),
					slog.String("rma_id", returns[i].RMAID))
			}
		}
	}
	return nil
}

func tendersTotal(tenders []RefundTender, want float64) bool {
	if len(tenders) == 0 {
		return false
	}
	cents := 0.0
	for _, tender := range tenders {
		cents += math.Round(tender.Amount * 100)
	}
	return math.Abs(cents-math.Round(want*100)) < 0.5
}

func (p *Provider) resolvedCookieFile() (string, error) {
	if p.cookieFile != "" {
		return p.cookieFile, nil
	}
	if p.profile != "" {
		path, err := amazongo.CookiePathForAccount(p.profile)
		if err != nil {
			return "", fmt.Errorf("failed to resolve Amazon account cookie file: %w", err)
		}
		return path, nil
	}
	path, err := amazongo.DefaultCookiePath()
	if err != nil {
		return "", fmt.Errorf("failed to resolve default Amazon cookie file: %w", err)
	}
	return path, nil
}

func (c *returnHistoryClient) Fetch(ctx context.Context) ([]ReturnRecord, error) {
	store, err := amazongo.NewCookieStore(c.cookieFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load Amazon cookies: %w", err)
	}

	cookies := store.ToHTTPCookies()
	for _, cookie := range cookies {
		normalizeReturnCookieValue(cookie)
	}
	if c.fingerprint == nil {
		c.fingerprint = store.BrowserFingerprint()
	}
	body, finalURL, err := c.fetchPage(ctx, c.historyURL, cookies)
	if err != nil {
		return nil, fmt.Errorf("amazon return-history request failed: %w", err)
	}
	if isReturnSignInPage(finalURL, body) {
		return nil, fmt.Errorf("return-center authentication required: open Amazon's Return Center with the account browser profile and sign in again: %w", amazongo.ErrSignInRequired)
	}

	baseURL, err := url.Parse(c.historyURL)
	if err != nil {
		return nil, fmt.Errorf("invalid Amazon return-history URL: %w", err)
	}
	returns, err := parseReturnHistory(bytes.NewReader(body), baseURL)
	if err != nil {
		return nil, err
	}
	for i := range returns {
		if !returns[i].HasRefundTotal || returns[i].statusURL == "" {
			continue
		}
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		if c.rateLimit > 0 {
			if err := llmretry.SleepWithContext(ctx, c.rateLimit); err != nil {
				return nil, err
			}
		}
		detail, detailURL, detailErr := c.fetchPage(ctx, returns[i].statusURL, cookies)
		if detailErr != nil {
			return nil, fmt.Errorf("amazon return status request failed for RMA %s: %w", returns[i].RMAID, detailErr)
		}
		if isReturnSignInPage(detailURL, detail) {
			return nil, fmt.Errorf("return-center authentication required while reading RMA %s: %w", returns[i].RMAID, amazongo.ErrSignInRequired)
		}
		if issuedAt, ok := parseRefundIssuedAt(detail, returns[i].RefundAmount); ok {
			returns[i].RefundIssuedAt = &issuedAt
		}
	}
	return returns, nil
}

func (c *returnHistoryClient) fetchPage(ctx context.Context, target string, cookies []*http.Cookie) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	userAgent := ""
	if c.fingerprint != nil {
		userAgent = c.fingerprint.UserAgent
	}
	if userAgent == "" {
		userAgent = amazonReturnUserAgent
	}
	req.Header.Set("User-Agent", userAgent)
	if c.fingerprint != nil {
		setOptionalHeader(req.Header, "Sec-CH-UA", c.fingerprint.SecCHUA)
		setOptionalHeader(req.Header, "Sec-CH-UA-Mobile", c.fingerprint.SecCHUAMobile)
		setOptionalHeader(req.Header, "Sec-CH-UA-Platform", c.fingerprint.SecCHUAPlatform)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	httpClient := wrapReturnHTTPClient(c.httpClient)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, httpsec.SanitizeTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, responseURL(resp), fmt.Errorf("returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, responseURL(resp), fmt.Errorf("failed to read response: %w", err)
	}
	return body, responseURL(resp), nil
}

func responseURL(resp *http.Response) *url.URL {
	if resp != nil && resp.Request != nil {
		return resp.Request.URL
	}
	return nil
}

func parseReturnHistory(reader io.Reader, baseURL *url.URL) ([]ReturnRecord, error) {
	doc, err := goquery.NewDocumentFromReader(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Amazon return history: %w", err)
	}

	returns := make([]ReturnRecord, 0)
	doc.Find(".a-box-group.a-spacing-extra-large").Each(func(_ int, group *goquery.Selection) {
		text := normalizedReturnText(group.Text())
		orderMatch := returnOrderIDPattern.FindStringSubmatch(text)
		createdMatch := returnCreatedPattern.FindStringSubmatch(text)
		if len(orderMatch) != 2 || len(createdMatch) != 2 {
			return
		}

		createdAt, parseErr := time.ParseInLocation("Jan 2, 2006", createdMatch[1], time.UTC)
		if parseErr != nil {
			return
		}

		record := ReturnRecord{
			OrderID:   orderMatch[1],
			CreatedAt: createdAt,
			Status:    normalizedReturnText(group.Find("h4").First().Text()),
			Items:     parseReturnedItems(group),
		}
		if len(record.Items) == 0 {
			return
		}
		if rmaMatch := returnRMAIDPattern.FindStringSubmatch(text); len(rmaMatch) == 2 {
			record.RMAID = rmaMatch[1]
		}
		if refundMatch := refundTotalPattern.FindStringSubmatch(text); len(refundMatch) == 2 {
			if amount, amountErr := parseReturnAmount(refundMatch[1]); amountErr == nil {
				record.RefundAmount = amount
				record.HasRefundTotal = true
			}
		}
		group.Find("a").EachWithBreak(func(_ int, link *goquery.Selection) bool {
			if !strings.EqualFold(normalizedReturnText(link.Text()), "View return/refund status") {
				return true
			}
			href, exists := link.Attr("href")
			if exists {
				record.statusURL = resolveReturnURL(baseURL, href)
			}
			return false
		})
		returns = append(returns, record)
	})

	return returns, nil
}

func parseReturnedItems(group *goquery.Selection) []ReturnedItem {
	items := make([]ReturnedItem, 0)
	seen := make(map[string]bool)
	group.Find(`a[href*="/gp/product/"]`).Each(func(_ int, link *goquery.Selection) {
		href, exists := link.Attr("href")
		if !exists {
			return
		}
		asinMatch := returnASINPattern.FindStringSubmatch(href)
		if len(asinMatch) != 2 || seen[asinMatch[1]] {
			return
		}
		name := normalizedReturnText(link.Text())
		if name == "" {
			return
		}
		item := ReturnedItem{ASIN: asinMatch[1], Name: name}
		itemText := normalizedReturnText(link.Closest(".a-fixed-left-grid-col.a-col-right").Text())
		priceMatches := returnPricePattern.FindAllStringSubmatch(itemText, -1)
		if len(priceMatches) > 0 {
			item.Price, _ = parseReturnAmount(priceMatches[len(priceMatches)-1][1])
		}
		seen[item.ASIN] = true
		items = append(items, item)
	})
	return items
}

func parseReturnAmount(value string) (float64, error) {
	return strconv.ParseFloat(strings.ReplaceAll(value, ",", ""), 64)
}

func parseRefundIssuedAt(body []byte, refundAmount float64) (time.Time, bool) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return time.Time{}, false
	}
	text := normalizedReturnText(doc.Text())
	for _, match := range refundIssuedPattern.FindAllStringSubmatch(text, -1) {
		if len(match) != 3 {
			continue
		}
		amount, err := parseReturnAmount(match[1])
		if err != nil || math.Abs(amount-refundAmount) > 0.001 {
			continue
		}
		issuedAt, err := time.ParseInLocation("Jan 2, 2006", match[2], time.UTC)
		if err == nil {
			return issuedAt, true
		}
	}
	return time.Time{}, false
}

func isAllowedAmazonReturnURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || strings.HasSuffix(host, ".") {
		return false
	}
	return host == "amazon.com" || strings.HasSuffix(host, ".amazon.com")
}

func resolveReturnURL(baseURL *url.URL, href string) string {
	parsed, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return ""
	}
	resolved := parsed
	if baseURL != nil {
		resolved = baseURL.ResolveReference(parsed)
	}
	if !isAllowedAmazonReturnURL(resolved) {
		return ""
	}
	return resolved.String()
}

func setOptionalHeader(header http.Header, name, value string) {
	if strings.TrimSpace(value) != "" {
		header.Set(name, value)
	}
}

func normalizeReturnCookieValue(cookie *http.Cookie) {
	if cookie == nil {
		return
	}
	// These cookies are only sent back to Amazon over HTTPS. Mark the imported
	// browser values with conservative attributes before attaching them to a
	// request; AddCookie serializes only the name and value.
	cookie.Secure = true
	cookie.HttpOnly = true
	cookie.SameSite = http.SameSiteLaxMode
	if len(cookie.Value) < 2 || cookie.Value[0] != '"' || cookie.Value[len(cookie.Value)-1] != '"' {
		return
	}
	unquoted, err := strconv.Unquote(cookie.Value)
	if err == nil {
		cookie.Value = unquoted
	}
}

func normalizedReturnText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func isReturnSignInPage(finalURL *url.URL, body []byte) bool {
	if finalURL != nil && strings.Contains(finalURL.Path, "/ap/signin") {
		return true
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "amazon sign-in") ||
		(strings.Contains(lower, "ap_email") && strings.Contains(lower, "ap_password"))
}
