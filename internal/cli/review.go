package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"golang.org/x/term"
)

// maxPickList caps how many category matches are listed at once.
const maxPickList = 20

// ValidateReviewFlags rejects unusable interactive flag combinations before
// anything is fetched. isTTY reports whether stdin is a real terminal.
func ValidateReviewFlags(flags SyncFlags, isTTY bool) error {
	if !flags.Interactive && !flags.ReviewLow {
		return nil
	}
	if flags.JSON {
		return asUsageError(errors.New("-json cannot be combined with -interactive or -review-low"))
	}
	if !isTTY {
		return errors.New("-interactive/-review-low need an interactive terminal on stdin; run from a terminal (stdin is not a TTY)")
	}
	return nil
}

// StdinIsTerminal reports whether stdin is an interactive terminal;
// term.IsTerminal rejects non-terminal character devices such as /dev/null.
func StdinIsTerminal() bool {
	return isReaderTerminal(os.Stdin)
}

func isReaderTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fd, ok := fileFD(f)
	if !ok {
		return false
	}
	return term.IsTerminal(fd)
}

// ConfigureReview installs the terminal reviewer on opts when -interactive or
// -review-low was requested. It returns true when review is enabled.
func ConfigureReview(opts *sync.Options, flags SyncFlags, in io.Reader, out io.Writer, rules []categorizer.Rule) bool {
	if !flags.Interactive && !flags.ReviewLow {
		return false
	}
	opts.Reviewer = NewTerminalReviewer(in, out, rules)
	opts.ReviewLow = flags.ReviewLow
	return true
}

// ConfigureReviewFromConfig compiles categorization rules from cfgRules (logging
// a warning on malformed rules) and installs the terminal reviewer when enabled.
func ConfigureReviewFromConfig(opts *sync.Options, flags SyncFlags, cfgRules []config.CategorizationRule, in io.Reader, out io.Writer, logger *slog.Logger) bool {
	if !flags.Interactive && !flags.ReviewLow {
		return false
	}
	rules, err := clients.CompileCategorizerRules(cfgRules)
	if err != nil && logger != nil {
		logger.Warn("Could not compile categorization rules for review warnings", "error", err)
	}
	return ConfigureReview(opts, flags, in, out, rules)
}

// terminalReviewer prompts on a terminal for approve / edit / skip / quit.
type terminalReviewer struct {
	in    *bufio.Reader
	out   io.Writer
	rules []categorizer.Rule
	st    outputStyler
	eof   bool
}

// NewTerminalReviewer returns a ReviewFunc that prompts on in/out. rules are
// the configured categorization rules, used to warn when a saved override
// would be shadowed by a rule. End of input is treated as quit, never approval.
func NewTerminalReviewer(in io.Reader, out io.Writer, rules []categorizer.Rule) handlers.ReviewFunc {
	r := &terminalReviewer{in: bufio.NewReader(in), out: out, rules: rules, st: newOutputStyler(out)}
	return r.review
}

func (r *terminalReviewer) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, format, args...)
}

// readLine returns the trimmed next input line; ok is false at EOF, and err is
// non-nil on underlying I/O failure so partial reads never act as approval.
func (r *terminalReviewer) readLine() (string, bool, error) {
	line, err := r.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false, fmt.Errorf("read review input: %w", err)
	}
	if errors.Is(err, io.EOF) && line == "" {
		r.eof = true
		return "", false, nil
	}
	return strings.TrimSpace(line), true, nil
}

func (r *terminalReviewer) review(ctx context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
	cats := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
	current := req.Result
	saveByIndex := make(map[int]bool)
	edited := false

	for {
		if err := ctx.Err(); err != nil {
			return handlers.ReviewDecision{Action: handlers.ReviewQuit}, err
		}
		r.render(req, current)
		r.printf("[a]pprove  [e]dit  [s]kip  [q]uit > ")
		answer, ok, readErr := r.readLine()
		if readErr != nil {
			return handlers.ReviewDecision{Action: handlers.ReviewQuit}, readErr
		}
		if !ok {
			r.printf("\nInput closed; quitting without changes.\n")
			return handlers.ReviewDecision{Action: handlers.ReviewQuit}, nil
		}
		switch strings.ToLower(answer) {
		case "a", "approve":
			if hasUnassignedCategory(cats) {
				r.printf("Cannot approve with unassigned items; use [e]dit to assign categories, or [s]kip/[q]uit.\n")
				continue
			}
			anySaved := false
			for _, s := range saveByIndex {
				if s {
					anySaved = true
					break
				}
			}
			dec := handlers.ReviewDecision{
				Action:        handlers.ReviewApprove,
				SaveOverrides: anySaved,
			}
			if edited {
				dec.Categorizations = cats
				dec.SaveByIndex = saveByIndex
			}
			return dec, nil
		case "s", "skip":
			return handlers.ReviewDecision{Action: handlers.ReviewSkip}, nil
		case "q", "quit":
			return handlers.ReviewDecision{Action: handlers.ReviewQuit}, nil
		case "e", "edit":
			updated, picked, changed, save, done, editErr := r.edit(req, cats)
			if editErr != nil {
				return handlers.ReviewDecision{Action: handlers.ReviewQuit}, editErr
			}
			if done {
				return handlers.ReviewDecision{Action: handlers.ReviewQuit}, nil
			}
			if !changed {
				continue
			}
			next, err := splitter.BuildSplitResult(req.Order, req.Transaction, req.Result.Items, updated)
			if err != nil {
				r.printf("Could not recompute splits: %v\n", err)
				continue
			}
			for _, idx := range picked {
				saveByIndex[idx] = save
			}
			cats, current, edited = updated, next, true
		default:
			r.printf("Please answer a, e, s or q.\n")
		}
	}
}

// render prints the proposal using the same split formatting as sync output.
func (r *terminalReviewer) render(req handlers.ReviewRequest, res *splitter.SplitResult) {
	kind := string(req.Kind)
	r.printf("\n%s %s  %s  %s\n",
		r.st.wrap(ansiBold, "Review "+kind),
		req.Order.GetID(),
		req.Order.GetDate().Format("2006-01-02"),
		formatOrderTotal(req.Order.GetTotal()))
	if req.DryRun {
		r.printf("%s\n", r.st.wrap(ansiDim, "(dry-run: nothing is written to Monarch; saved choices still update the local cache)"))
	}
	if req.Consolidating {
		r.printf("%s\n", r.st.wrap(ansiDim, fmt.Sprintf("(approving merges %d Monarch charges into one; amounts below are finalized after merging)", req.TransactionCount)))
	}
	txAmount := 0.0
	if req.Transaction != nil {
		txAmount = req.Transaction.Amount
	}
	splits, unpricedMulti := proposalSplits(res, txAmount)
	if unpricedMulti {
		r.printf("%s\n", r.st.wrap(ansiDim, "(no item prices: approving writes grouped item notes only and flags for review in Monarch; edit all items to one category to assign it)"))
	}
	renderSplits(r.out, r.st, splits, true, req.ReviewThreshold, unpricedMulti)
}

func hasUnassignedCategory(cats []categorizer.ItemCategorization) bool {
	for _, c := range cats {
		if strings.TrimSpace(c.CategoryID) == "" {
			return true
		}
	}
	return false
}

// proposalSplits converts a split result into the shared SplitReport shape and
// reports whether the proposal is an unpriced multi-category notes-only write.
func proposalSplits(res *splitter.SplitResult, txAmount float64) ([]sync.SplitReport, bool) {
	order := []string{}
	byCat := map[string]*sync.SplitReport{}
	subtotalByCat := map[string]float64{}
	totalAbsSub := 0.0
	for i, cat := range res.Categorizations {
		if i >= len(res.Items) {
			break
		}
		catID := strings.TrimSpace(cat.CategoryID)
		sr, ok := byCat[catID]
		if !ok {
			catName := cat.CategoryName
			if catID == "" {
				catName = "(unassigned)"
			}
			sr = &sync.SplitReport{CategoryID: catID, CategoryName: catName}
			byCat[catID] = sr
			order = append(order, catID)
		}
		item := res.Items[i]
		absPrice := math.Abs(item.Price)
		subtotalByCat[catID] += absPrice
		totalAbsSub += absPrice
		sr.Items = append(sr.Items, sync.ItemReport{
			Name:              item.Name,
			Price:             item.Price,
			Quantity:          item.Quantity,
			Source:            cat.Source,
			CacheSource:       cat.CacheSource,
			Confidence:        cat.Confidence,
			ConfidenceUnknown: cat.ConfidenceUnknown,
			NeedsReview:       cat.NeedsReview,
		})
	}
	_, hasUnassigned := byCat[""]
	unpricedMulti := len(res.Splits) == 0 && !hasUnassigned && len(byCat) > 1 && totalAbsSub == 0
	if len(res.Splits) == 0 {
		if len(byCat) == 1 {
			if sr, ok := byCat[strings.TrimSpace(res.CategoryID)]; ok {
				sr.Amount = txAmount
			} else if len(order) == 1 {
				byCat[order[0]].Amount = txAmount
			}
		} else if len(byCat) > 1 && txAmount != 0 && totalAbsSub > 0 {
			sign := 1.0
			if txAmount < 0 {
				sign = -1.0
			}
			totalCents := int64(math.Round(math.Abs(txAmount) * 100))
			type allocShare struct {
				idx  int
				frac float64
			}
			allocCents := make([]int64, len(order))
			remainders := make([]allocShare, len(order))
			var allocated int64
			for idx, id := range order {
				share := subtotalByCat[id] / totalAbsSub
				exact := share * float64(totalCents)
				fl := int64(math.Floor(exact))
				allocCents[idx] = fl
				allocated += fl
				remainders[idx] = allocShare{idx: idx, frac: exact - float64(fl)}
			}
			rem := totalCents - allocated
			if rem > 0 {
				sort.SliceStable(remainders, func(i, j int) bool {
					return remainders[i].frac > remainders[j].frac
				})
				for i := int64(0); i < rem && i < int64(len(remainders)); i++ {
					allocCents[remainders[i].idx]++
				}
			}
			for idx, id := range order {
				byCat[id].Amount = float64(allocCents[idx]) / 100.0 * sign
			}
		}
	}
	for _, s := range res.Splits {
		if sr, ok := byCat[s.CategoryID]; ok {
			sr.Amount = s.Amount
		}
	}
	out := make([]sync.SplitReport, 0, len(order))
	for _, id := range order {
		out = append(out, *byCat[id])
	}
	return out, unpricedMulti
}

// edit runs the item + category picker. It returns the updated categorizations,
// the indices edited, whether anything changed, whether to save those items,
// done=true on closed input, and err on I/O failure.
func (r *terminalReviewer) edit(req handlers.ReviewRequest, cats []categorizer.ItemCategorization) (updated []categorizer.ItemCategorization, picked []int, changed, save, done bool, err error) {
	items := req.Result.Items
	r.printf("\nItems:\n")
	for i, c := range cats {
		if i >= len(items) {
			break
		}
		catName := c.CategoryName
		if strings.TrimSpace(c.CategoryID) == "" || strings.TrimSpace(catName) == "" {
			catName = "(unassigned)"
		}
		r.printf("  %2d. %s $%.2f  -> %s\n", i+1, items[i].Name, items[i].Price, catName)
	}
	r.printf("Items to recategorize (e.g. 1,3-5; blank cancels) > ")
	line, ok, readErr := r.readLine()
	if readErr != nil {
		return cats, nil, false, false, true, readErr
	}
	if !ok {
		return cats, nil, false, false, true, nil
	}
	picked, selErr := parseItemSelection(line, len(items))
	if selErr != nil {
		r.printf("%v\n", selErr)
		return cats, nil, false, false, false, nil
	}
	if len(picked) == 0 {
		return cats, nil, false, false, false, nil
	}
	picked = expandSameName(picked, items)
	if len(picked) > 0 {
		r.printf("Applying to: %s\n", describePicked(picked, items))
	}

	cat, ok, eof, pickErr := r.pickCategory(req.Categories)
	if pickErr != nil {
		return cats, nil, false, false, true, pickErr
	}
	if eof {
		return cats, nil, false, false, true, nil
	}
	if !ok {
		return cats, nil, false, false, false, nil
	}

	updated = append([]categorizer.ItemCategorization(nil), cats...)
	for _, idx := range picked {
		updated[idx].CategoryID = cat.ID
		updated[idx].CategoryName = cat.Name
		updated[idx].Confidence = 1.0
		updated[idx].Source = categorizer.SourceUser
		updated[idx].NeedsReview = false
		updated[idx].CacheSource = ""
	}

	conflicts := r.ruleConflicts(picked, items, req.Order.GetProviderName())
	for _, c := range conflicts {
		r.printf("%s\n", r.st.wrap(ansiYellow, c))
	}
	def := "Y/n"
	if len(conflicts) > 0 {
		def = "y/N"
	}
	r.printf("Save this choice for future runs? [%s] > ", def)
	ans, ok, readErr := r.readLine()
	if readErr != nil {
		return cats, nil, false, false, true, readErr
	}
	if !ok {
		return cats, nil, false, false, true, nil
	}
	switch strings.ToLower(ans) {
	case "y", "yes":
		save = true
	case "n", "no":
		save = false
	default:
		save = len(conflicts) == 0
	}
	return updated, picked, true, save, false, nil
}

// ruleConflicts warns about configured rules that outrank a saved override.
func (r *terminalReviewer) ruleConflicts(picked []int, items []categorizer.Item, provider string) []string {
	var warnings []string
	for _, idx := range picked {
		name, ok := categorizer.FindRule(r.rules, categorizer.Item{Name: items[idx].Name, Provider: provider})
		if ok {
			warnings = append(warnings, fmt.Sprintf("warning: a config rule maps %q to %q and takes precedence over saved choices", items[idx].Name, name))
		}
	}
	return warnings
}

// pickCategory asks for a category by number or fuzzy/substring search.
func (r *terminalReviewer) pickCategory(all []categorizer.Category) (cat categorizer.Category, ok, eof bool, err error) {
	candidates := all
	shownCount := len(all)
	listed := false
	for {
		if !listed {
			r.printf("Category (name search, number, ? to list all; blank cancels) > ")
		} else {
			r.printf("Pick 1-%d, refine the search, or blank to cancel > ", shownCount)
		}
		line, got, readErr := r.readLine()
		if readErr != nil {
			return categorizer.Category{}, false, true, readErr
		}
		if !got {
			return categorizer.Category{}, false, true, nil
		}
		if line == "" {
			return categorizer.Category{}, false, false, nil
		}
		if line == "?" {
			sorted := append([]categorizer.Category(nil), all...)
			sortCategories(sorted)
			candidates = sorted
			shownCount = r.listCategories(candidates, true)
			listed = shownCount > 0
			continue
		}
		if n, convErr := strconv.Atoi(line); convErr == nil {
			if n >= 1 && n <= shownCount && n <= len(candidates) {
				return candidates[n-1], true, false, nil
			}
			r.printf("Number out of range.\n")
			continue
		}
		matches := searchCategories(all, line)
		switch len(matches) {
		case 0:
			r.printf("No category matches %q.\n", line)
			candidates = all
			shownCount = len(all)
			listed = false
		case 1:
			return matches[0], true, false, nil
		default:
			candidates = matches
			shownCount = r.listCategories(candidates, false)
			listed = shownCount > 0
		}
	}
}

func (r *terminalReviewer) listCategories(cats []categorizer.Category, showAll bool) int {
	limit := len(cats)
	if !showAll && limit > maxPickList {
		limit = maxPickList
	}
	for i := 0; i < limit; i++ {
		group := ""
		if cats[i].GroupName != "" {
			group = r.st.wrap(ansiDim, "  ("+cats[i].GroupName+")")
		}
		r.printf("  %2d. %s%s\n", i+1, cats[i].Name, group)
	}
	if len(cats) > limit {
		r.printf("  ... %d more; refine your search or type ? to list all\n", len(cats)-limit)
	}
	return limit
}

func sortCategories(cats []categorizer.Category) {
	sort.SliceStable(cats, func(i, j int) bool {
		if cats[i].Name != cats[j].Name {
			return cats[i].Name < cats[j].Name
		}
		return cats[i].GroupName < cats[j].GroupName
	})
}

// searchCategories matches case-insensitively by substring, falling back to an
// in-order subsequence match so "grcs" finds "Groceries". Ordered by name.
func searchCategories(all []categorizer.Category, query string) []categorizer.Category {
	q := strings.ToLower(strings.TrimSpace(query))
	var exact, sub, fuzzy []categorizer.Category
	for _, c := range all {
		name := strings.ToLower(c.Name)
		group := strings.ToLower(c.GroupName)
		switch {
		case name == q:
			exact = append(exact, c)
		case strings.Contains(name, q) || (group != "" && strings.Contains(group, q)):
			sub = append(sub, c)
		case isSubsequence(q, name):
			fuzzy = append(fuzzy, c)
		}
	}
	for _, set := range [][]categorizer.Category{exact, sub, fuzzy} {
		if len(set) > 0 {
			sortCategories(set)
			return set
		}
	}
	return nil
}

func isSubsequence(needle, hay string) bool {
	if needle == "" {
		return false
	}
	i := 0
	for _, ch := range hay {
		if i < len(needle) && rune(needle[i]) == ch {
			i++
		}
	}
	return i == len(needle)
}

// parseItemSelection parses "1,3-5" into zero-based, de-duplicated indices.
func parseItemSelection(input string, n int) ([]int, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, nil
	}
	seen := map[int]bool{}
	var out []int
	add := func(v int) error {
		if v < 1 || v > n {
			return fmt.Errorf("item %d is out of range (1-%d)", v, n)
		}
		if !seen[v-1] {
			seen[v-1] = true
			out = append(out, v-1)
		}
		return nil
	}
	for _, part := range strings.Split(input, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if lo, hi, isRange := strings.Cut(part, "-"); isRange {
			a, err1 := strconv.Atoi(strings.TrimSpace(lo))
			b, err2 := strconv.Atoi(strings.TrimSpace(hi))
			if err1 != nil || err2 != nil || a > b {
				return nil, fmt.Errorf("invalid range %q", part)
			}
			for v := a; v <= b; v++ {
				if err := add(v); err != nil {
					return nil, err
				}
			}
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("invalid item number %q", part)
		}
		if err := add(v); err != nil {
			return nil, err
		}
	}
	sort.Ints(out)
	return out, nil
}

// expandSameName adds every other item in the order sharing a picked item's
// normalized name, since the cache is keyed by name and applies to all of them.
func expandSameName(picked []int, items []categorizer.Item) []int {
	names := map[string]bool{}
	for _, i := range picked {
		names[categorizer.NormalizeItemName(items[i].Name)] = true
	}
	var out []int
	for i, it := range items {
		if names[categorizer.NormalizeItemName(it.Name)] {
			out = append(out, i)
		}
	}
	return out
}

func describePicked(picked []int, items []categorizer.Item) string {
	parts := make([]string, 0, len(picked))
	for _, i := range picked {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, items[i].Name))
	}
	return strings.Join(parts, "; ")
}
