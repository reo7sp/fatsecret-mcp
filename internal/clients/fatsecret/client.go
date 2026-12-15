package fatsecret

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/imroc/req/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
	"fatsecret-mcp/internal/utils/foodfields"
	"fatsecret-mcp/internal/utils/requesterror"
)

const (
	fatSecretHost       = "foods.fatsecret.com"
	maxPageBytes        = 4 << 20
	ErrRateLimitTimeout = requesterror.Message("FatSecret request timed out in the rate-limit queue.")
	errRateLimited      = requesterror.Message("FatSecret is rate limiting requests (HTTP 429). Please try again later.")
)

var (
	ErrSessionExpired         = fatsecretcookie.ErrRejected
	errUnexpectedPage         = errors.New("FatSecret returned an unexpected page")
	errEntryEditorUnavailable = fmt.Errorf("FatSecret redirected the diary entry editor to the home page: %w", errUnexpectedPage)
	errHTTPTimeout            = fmt.Errorf("FatSecret HTTP timeout: %w", context.DeadlineExceeded)
)

type TLSProfile string

var tlsProfiles = map[TLSProfile]func(*req.Client) *req.Client{
	"chrome":  (*req.Client).ImpersonateChrome,
	"firefox": (*req.Client).ImpersonateFirefox,
	"safari":  (*req.Client).ImpersonateSafari,
}

func (profile TLSProfile) Validate() error {
	if _, ok := tlsProfiles[profile]; !ok {
		return errors.New("expected chrome, firefox, or safari")
	}

	return nil
}

type Config struct {
	HTTPTimeout           time.Duration
	HTTPRequestsPerSecond int
	TLSProfile            TLSProfile
}

type Client struct {
	baseHTTPClient *req.Client
	httpTimeout    time.Duration
	transport      *rateLimitedTransport
}

type rateLimitedTransport struct {
	transport http.RoundTripper
	interval  time.Duration
	head      chan struct{}
	next      time.Time
}

func (t *rateLimitedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.send(request)
	if err != nil {
		return nil, fmt.Errorf("FatSecret HTTP transport: first attempt: %w", err)
	}
	// FatSecret also uses GET for diary deletion.
	if response.StatusCode != http.StatusTooManyRequests || request.Method != http.MethodGet || isDeleteEntry(request.URL) {
		return response, nil
	}

	delay := retryDelay(response.Header.Get("Retry-After"))
	ctx := request.Context()
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return response, nil
	}
	response.Body.Close()

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("FatSecret HTTP transport: wait after HTTP 429: %w", context.Cause(ctx))
	case <-timer.C:
	}

	response, err = t.send(request.Clone(ctx))
	if err != nil {
		return nil, fmt.Errorf("FatSecret HTTP transport: retry after HTTP 429: %w", err)
	}

	return response, nil
}

func retryDelay(value string) time.Duration {
	seconds, err := strconv.ParseUint(value, 10, 32)
	if err == nil {
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(value)
	if err == nil {
		return max(0, time.Until(when))
	}

	return time.Second
}

func (t *rateLimitedTransport) send(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	err := t.wait(ctx)
	if err != nil {
		if errors.Is(err, errHTTPTimeout) {
			return nil, fmt.Errorf("FatSecret HTTP transport: wait for a request slot: %w", ErrRateLimitTimeout)
		}

		return nil, fmt.Errorf("FatSecret HTTP transport: wait for a request slot: %w", err)
	}

	response, err := t.transport.RoundTrip(request)
	if err != nil {
		return nil, fmt.Errorf("FatSecret HTTP transport: send queued request: %w", err)
	}

	return response, nil
}

func (t *rateLimitedTransport) wait(ctx context.Context) error {
	if t.interval == 0 {
		return nil
	}

	// Only the first waiter holds the gate and runs a timer. Cancelled waiters
	// leave without reserving any future slots.
	select {
	case t.head <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("FatSecret rate limiter: enter queue: %w", context.Cause(ctx))
	}
	defer func() { <-t.head }()

	if delay := time.Until(t.next); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-timer.C:
		case <-ctx.Done():
			return fmt.Errorf("FatSecret rate limiter: wait for next slot: %w", context.Cause(ctx))
		}
	}
	if err := context.Cause(ctx); err != nil {
		return fmt.Errorf("FatSecret rate limiter: check cancellation before admission: %w", err)
	}
	t.next = time.Now().Add(t.interval)

	return nil
}

func NewClient(config Config, transport http.RoundTripper) *Client {
	browserClient := req.C().DisableAutoReadResponse().SetTimeout(0)
	if configure := tlsProfiles[config.TLSProfile]; configure != nil {
		configure(browserClient)
		// FatSecret page parsers expect English meal names and form labels.
		browserClient.SetCommonHeader("Accept-Language", "en")
	}
	if transport == nil {
		transport = browserClient.GetTransport()
	}

	var interval time.Duration
	if config.HTTPRequestsPerSecond > 0 {
		interval = (time.Second-1)/time.Duration(config.HTTPRequestsPerSecond) + 1
	}
	rateLimited := &rateLimitedTransport{
		transport: transport,
		interval:  interval,
		head:      make(chan struct{}, 1),
	}

	browserClient.SetRedirectPolicy(func(request *http.Request, previous []*http.Request) error {
		if !isURL(request.URL) || len(previous) >= 5 || isDeleteEntry(request.URL) ||
			(previous[len(previous)-1].Method == http.MethodPost && request.Method == http.MethodPost) {
			return http.ErrUseLastResponse
		}

		return nil
	})

	return &Client{
		baseHTTPClient: browserClient.Clone(),
		httpTimeout:    config.HTTPTimeout,
		transport:      rateLimited,
	}
}

func isDeleteEntry(address *url.URL) bool {
	query := address.Query()

	return address.Path == "/Diary.aspx" && query.Get("pa") == "fj" && query.Get("action") == "deleteentry"
}

func isURL(address *url.URL) bool {
	return address.Scheme == "https" && address.Host == fatSecretHost && address.User == nil
}

// InstrumentHTTP must be called before the client starts handling requests.
func (c *Client) InstrumentHTTP() prometheus.Collector {
	registry := prometheus.NewRegistry()
	register := promauto.With(registry)
	requests := register.NewCounterVec(prometheus.CounterOpts{
		Name: "fatsecret_mcp_fatsecret_http_requests_total",
		Help: "HTTP requests sent to FatSecret by response status or transport error.",
	}, []string{"status"})
	duration := register.NewHistogram(prometheus.HistogramOpts{
		Name:    "fatsecret_mcp_fatsecret_http_request_duration_seconds",
		Help:    "Time to receive a FatSecret HTTP response or transport error, excluding rate-limit queue time.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15, 30},
	})
	transport := c.transport.transport
	c.transport.transport = promhttp.RoundTripperFunc(
		func(request *http.Request) (*http.Response, error) {
			started := time.Now()
			response, err := transport.RoundTrip(request)
			duration.Observe(time.Since(started).Seconds())
			if err != nil {
				requests.WithLabelValues("transport_error").Inc()

				return nil, fmt.Errorf("FatSecret HTTP client: send instrumented request: %w", err)
			}
			requests.WithLabelValues(strconv.Itoa(response.StatusCode)).Inc()

			return response, nil
		},
	)

	return registry
}

type diaryDay int64

func (day diaryDay) url(query url.Values) *url.URL {
	query.Set("dt", strconv.FormatInt(int64(day), 10))

	return &url.URL{
		Scheme:   "https",
		Host:     fatSecretHost,
		Path:     "/Diary.aspx",
		RawQuery: query.Encode(),
	}
}

func (day diaryDay) diaryURL() *url.URL {
	return day.url(url.Values{"pa": {"fj"}})
}

func (day diaryDay) entryURL(id int64) *url.URL {
	return day.url(url.Values{"pa": {"fjrd"}, "eid": {strconv.FormatInt(id, 10)}})
}

func (day diaryDay) portionsURL(id int64) *url.URL {
	return day.url(url.Values{"pa": {"fjrd"}, "rid": {strconv.FormatInt(id, 10)}})
}

func (day diaryDay) customFoodURL(id int64) *url.URL {
	return day.url(url.Values{"pa": {"fjcr"}, "rid": {strconv.FormatInt(id, 10)}})
}

// ValidateSession checks the sign-out link on GET /Diary.aspx?pa=fj for the current day.
func (c *Client) ValidateSession(ctx context.Context, authCookie fatsecretcookie.Auth) error {
	if !authCookie.Valid() {
		return errors.New("expected a valid .FSASPXAUTH cookie for diary access")
	}

	pageClient, err := c.newPageClient(authCookie)
	if err != nil {
		return fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	epochDay := time.Now().Unix() / 86400
	page, err := pageClient.getDiaryPage(ctx, diaryDay(epochDay).diaryURL())
	if err != nil {
		return fmt.Errorf("FatSecret client: verify authenticated FatSecret diary access: %w", err)
	}
	if !page.signedIn() {
		return fmt.Errorf("FatSecret client: verify signed-in FatSecret diary page: %w", ErrSessionExpired)
	}

	return nil
}

var ErrEntryNotFound = errors.New("FatSecret diary entry not found")

var (
	ErrWriteUnconfirmed   = errors.New("FatSecret write outcome is unknown")
	ErrDiaryEntryMismatch = errors.New("FatSecret diary entry differs from requested values")
	mealIDs               = map[string]string{"breakfast": "1", "lunch": "2", "dinner": "3", "other": "4"}
)

type DiaryEntry struct {
	EntryID   int64
	FoodID    int64
	Name      string
	Meal      string
	Amount    float64
	PortionID int64
	Portion   string
	Calories  *float64
	Protein   *float64
	Fat       *float64
	Carbs     *float64
}

type CreateDiaryEntryRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	FoodID     int64
	Name       string
	Meal       string
	Amount     float64
	PortionID  *int64
}

func (request *CreateDiaryEntryRequest) ValidateAndNormalize() error {
	request.Name = strings.TrimSpace(request.Name)

	_, validMeal := mealIDs[request.Meal]
	if !validMeal || request.FoodID <= 0 || request.Name == "" || len(request.Name) > 250 ||
		request.Amount <= 0 || math.IsNaN(request.Amount) || math.IsInf(request.Amount, 0) {
		return requesterror.Message("invalid food ID, name, meal, or amount")
	}

	return nil
}

type CreateDiaryEntryResponse struct {
	Entry DiaryEntry
}

// CreateDiaryEntry reads the diary (GET /Diary.aspx?pa=fj) and available portions
// from GET /Diary.aspx?pa=fjrd&rid={rid}, then POSTs action=Save to that editor.
// It verifies the new eid in the diary and opens its fjrd editor.
func (c *Client) CreateDiaryEntry(ctx context.Context, request CreateDiaryEntryRequest) (CreateDiaryEntryResponse, error) {
	err := request.ValidateAndNormalize()
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: validate FatSecret CreateDiaryEntry request: %w", err)
	}

	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	day := diaryDay(request.Day)
	mealID := mealIDs[request.Meal]

	diary := day.diaryURL()
	before, err := pageClient.getEntryLinks(ctx, diary)
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: read diary before saving FatSecret food %d: %w", request.FoodID, err)
	}
	foodURL := day.portionsURL(request.FoodID)
	options, err := pageClient.getPortions(ctx, getPortionsRequest{
		URL:    foodURL,
		FoodID: request.FoodID,
	})
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: list portions for FatSecret food %d before logging: %w", request.FoodID, err)
	}

	var selected *Portion
	for _, option := range options.Portions {
		if (request.PortionID != nil && *request.PortionID == option.ID) ||
			(request.PortionID == nil && (option.Grams || len(options.Portions) == 1)) {
			selected = &option
			break
		}
	}
	if selected == nil || (selected.Grams && math.Trunc(request.Amount) != request.Amount) {
		return CreateDiaryEntryResponse{}, requesterror.Message("choose a valid portion; gram quantities must be whole numbers")
	}

	form := url.Values{
		"dtb":           {strconv.FormatInt(request.Day, 10)},
		"meal":          {mealID},
		"entryname":     {request.Name},
		"portionamount": {strconv.FormatFloat(request.Amount, 'f', -1, 64)},
		"action":        {"Save"},
	}
	if selected.ID != 0 {
		form.Set("portionid", strconv.FormatInt(selected.ID, 10))
	}
	_, err = pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodPost,
		URL:    foodURL,
		Form:   form,
	})
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret /Diary.aspx?pa=fjrd food %d: submit diary entry: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, err))
	}

	after, err := pageClient.getEntryLinks(ctx, diary)
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret diary on day %d: reload after creating entry: %w", request.Day, errors.Join(ErrWriteUnconfirmed, err))
	}

	addedID := after.ids().addedSince(before.ids())
	if addedID == 0 {
		return CreateDiaryEntryResponse{}, ErrWriteUnconfirmed
	}

	entryURL := day.entryURL(addedID)
	entry, err := pageClient.getEntry(ctx, entryURL)
	if err != nil || entry.FoodID != request.FoodID || entry.Name != request.Name ||
		entry.Meal != request.Meal || entry.PortionID != selected.ID || entry.Amount != request.Amount {
		return CreateDiaryEntryResponse{}, fmt.Errorf("FatSecret diary entry %d: verify saved values: %w", addedID, errors.Join(ErrWriteUnconfirmed, err))
	}

	return CreateDiaryEntryResponse{Entry: entry}, nil
}

type Food struct {
	FoodID int64
	Name   string
	Brand  string
}

type ListDiaryEntriesRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
}

type ListDiaryEntriesResponse struct {
	Entries []DiaryEntry
}

// ListDiaryEntries reads GET /Diary.aspx?pa=fj and opens each entry with
// GET /Diary.aspx?pa=fjrd&dt={dt}&eid={eid}.
func (c *Client) ListDiaryEntries(ctx context.Context, request ListDiaryEntriesRequest) (ListDiaryEntriesResponse, error) {
	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return ListDiaryEntriesResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	links, err := pageClient.getEntryLinks(ctx, diaryDay(request.Day).diaryURL())
	if err != nil {
		return ListDiaryEntriesResponse{}, fmt.Errorf("FatSecret client: list FatSecret diary entries for day %d: %w", request.Day, err)
	}

	entries := make([]DiaryEntry, 0, len(links))
	for _, link := range links {
		entryURL := diaryDay(request.Day).entryURL(link.id)
		entry, err := pageClient.getEntry(ctx, entryURL)
		switch {
		case errors.Is(err, errEntryEditorUnavailable) && link.name != "" && link.meal != "":
			entry = DiaryEntry{
				EntryID: link.id,
				Name:    link.name,
				Meal:    link.meal,
			}
		case err != nil:
			return ListDiaryEntriesResponse{}, fmt.Errorf("FatSecret client: read FatSecret diary entry %d for day %d: %w", link.id, request.Day, err)
		}

		entry.Portion = link.portion
		entry.Calories = link.calories
		entry.Protein = link.protein
		entry.Fat = link.fat
		entry.Carbs = link.carbs
		entries = append(entries, entry)
	}

	return ListDiaryEntriesResponse{Entries: entries}, nil
}

type UpdateDiaryEntryRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	EntryID    int64
	Name       *string
	Meal       *string
	Amount     *float64
	PortionID  *int64
}

func (request *UpdateDiaryEntryRequest) ValidateAndNormalize() error {
	if request.Name != nil {
		request.Name = new(strings.TrimSpace(*request.Name))
	}

	if request.Name != nil {
		if *request.Name == "" || len(*request.Name) > 250 {
			return requesterror.Message("diary entry name must contain 1–250 bytes")
		}
	}
	if request.Meal != nil {
		if _, ok := mealIDs[*request.Meal]; !ok {
			return requesterror.Message("meal must be breakfast, lunch, dinner, or other")
		}
	}
	if request.Amount != nil && (*request.Amount <= 0 || math.IsNaN(*request.Amount) || math.IsInf(*request.Amount, 0)) {
		return requesterror.Message("diary entry amount must be positive and finite")
	}

	return nil
}

type UpdateDiaryEntryResponse struct {
	Entry DiaryEntry
}

// UpdateDiaryEntry finds the eid on GET /Diary.aspx?pa=fj and opens its fjrd editor.
// It POSTs changed fields and action=Save to /Diary.aspx?pa=fjrd, then GETs the editor again.
func (c *Client) UpdateDiaryEntry(ctx context.Context, request UpdateDiaryEntryRequest) (UpdateDiaryEntryResponse, error) {
	err := request.ValidateAndNormalize()
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: validate FatSecret UpdateDiaryEntry request: %w", err)
	}

	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	links, err := pageClient.getEntryLinks(ctx, diaryDay(request.Day).diaryURL())
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: list FatSecret diary entries before updating entry %d: %w", request.EntryID, err)
	}
	if !links.contains(request.EntryID) {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: find FatSecret entry %d on day %d: %w", request.EntryID, request.Day, ErrEntryNotFound)
	}

	day := diaryDay(request.Day)
	readURL := day.entryURL(request.EntryID)
	form, err := pageClient.getEntryForm(ctx, readURL)
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: open editor for FatSecret diary entry %d: %w", request.EntryID, err)
	}
	currentEntry, err := form.diaryEntry()
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: read fields for FatSecret diary entry %d: %w", request.EntryID, err)
	}

	expectedURL := day.url(url.Values{
		"pa":  {"fjrd"},
		"eid": {strconv.FormatInt(request.EntryID, 10)},
		"rid": {strconv.FormatInt(currentEntry.FoodID, 10)},
	})
	postURL, err := form.postURL(expectedURL)
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: validate POST form for FatSecret diary entry %d: %w", request.EntryID, err)
	}

	fields, expectedEntry, err := form.entryUpdate(request, currentEntry)
	if err != nil {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret client: prepare FatSecret diary entry %d for update: %w", request.EntryID, err)
	}
	if expectedEntry == currentEntry {
		return UpdateDiaryEntryResponse{Entry: currentEntry}, nil
	}

	_, writeErr := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodPost,
		URL:    postURL,
		Form:   fields,
	})

	entry, err := pageClient.getEntry(ctx, readURL)
	if err != nil || (writeErr != nil && entry != expectedEntry) {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret diary entry %d: verify update: %w", request.EntryID, errors.Join(ErrWriteUnconfirmed, writeErr, err))
	}
	if entry != expectedEntry {
		return UpdateDiaryEntryResponse{}, fmt.Errorf("FatSecret diary entry %d: verify update: %w", request.EntryID, errors.Join(ErrWriteUnconfirmed, ErrDiaryEntryMismatch))
	}

	return UpdateDiaryEntryResponse{Entry: entry}, nil
}

type DeleteDiaryEntryRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	EntryID    int64
}

type DeleteDiaryEntryResponse struct {
	Deleted bool
}

// DeleteDiaryEntry follows the GET /Diary.aspx?pa=fj&action=deleteentry action
// for the selected eid and dt, then checks GET /Diary.aspx?pa=fj for its removal.
func (c *Client) DeleteDiaryEntry(ctx context.Context, request DeleteDiaryEntryRequest) (DeleteDiaryEntryResponse, error) {
	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return DeleteDiaryEntryResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	diary := diaryDay(request.Day).diaryURL()
	page, err := pageClient.getDiaryPage(ctx, diary)
	if err != nil {
		return DeleteDiaryEntryResponse{}, fmt.Errorf("FatSecret client: load FatSecret diary before deleting entry %d on day %d: %w", request.EntryID, request.Day, err)
	}

	canDelete, err := page.canDeleteEntry(request.EntryID)
	if err != nil {
		return DeleteDiaryEntryResponse{}, fmt.Errorf("FatSecret client: check FatSecret delete action for entry %d: %w", request.EntryID, err)
	}
	if !canDelete {
		return DeleteDiaryEntryResponse{}, nil
	}

	deleteURL := diaryDay(request.Day).url(url.Values{
		"pa":     {"fj"},
		"action": {"deleteentry"},
		"eid":    {strconv.FormatInt(request.EntryID, 10)},
	})
	_, deleteErr := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    deleteURL,
	})

	entries, err := pageClient.getEntryLinks(ctx, diary)
	if err != nil {
		return DeleteDiaryEntryResponse{}, fmt.Errorf("FatSecret client: verify deletion of FatSecret diary entry %d on day %d: %w", request.EntryID, request.Day, errors.Join(ErrWriteUnconfirmed, deleteErr, err))
	}
	if entries.contains(request.EntryID) {
		return DeleteDiaryEntryResponse{}, fmt.Errorf("FatSecret client: verify deletion of FatSecret diary entry %d on day %d: %w", request.EntryID, request.Day, errors.Join(ErrWriteUnconfirmed, deleteErr))
	}

	return DeleteDiaryEntryResponse{Deleted: true}, nil
}

type SearchDiaryFoodsRequest struct {
	AuthCookie fatsecretcookie.Auth
	Query      string
	StartDay   int64
	EndDay     int64
	Limit      int
}

func (request *SearchDiaryFoodsRequest) ValidateAndNormalize() error {
	request.Query = strings.ToLower(strings.TrimSpace(request.Query))
	if request.Limit == 0 {
		request.Limit = 20
	}

	if request.Query == "" {
		return requesterror.Message("diary search query must not be empty")
	}
	if request.StartDay < 0 || request.EndDay < request.StartDay || request.EndDay-request.StartDay >= 31 {
		return requesterror.Message("diary search requires an inclusive range of 1–31 days")
	}
	if request.Limit < 0 || request.Limit > 50 {
		return requesterror.Message("diary search limit must be between 1 and 50")
	}

	return nil
}

type SearchDiaryFoodsResponse struct {
	Foods   []Food
	HasMore bool
}

// SearchDiaryFoods reads GET /Diary.aspx?pa=fj for each day and opens
// GET /Diary.aspx?pa=fjrd&dt={dt}&eid={eid} to read the brand shown on each food card.
func (c *Client) SearchDiaryFoods(ctx context.Context, request SearchDiaryFoodsRequest) (SearchDiaryFoodsResponse, error) {
	err := request.ValidateAndNormalize()
	if err != nil {
		return SearchDiaryFoodsResponse{}, fmt.Errorf("FatSecret client: validate FatSecret SearchDiaryFoods request: %w", err)
	}

	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return SearchDiaryFoodsResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	response := SearchDiaryFoodsResponse{Foods: make([]Food, 0, request.Limit)}
	for day := request.EndDay; day >= request.StartDay; day-- {
		links, err := pageClient.getEntryLinks(ctx, diaryDay(day).diaryURL())
		if err != nil {
			return SearchDiaryFoodsResponse{}, fmt.Errorf("FatSecret client: search entry links in the FatSecret diary for day %d: %w", day, err)
		}

		for _, link := range links {
			form, err := pageClient.getEntryForm(ctx, diaryDay(day).entryURL(link.id))
			if err != nil {
				return SearchDiaryFoodsResponse{}, fmt.Errorf("FatSecret client: open food card for FatSecret diary entry %d on day %d: %w", link.id, day, err)
			}
			brand := form.foodBrand()
			if !strings.Contains(strings.ToLower(brand+" "+link.name), request.Query) {
				continue
			}
			if len(response.Foods) == request.Limit {
				response.HasMore = true

				return response, nil
			}

			entry, err := form.diaryEntry()
			if err != nil {
				return SearchDiaryFoodsResponse{}, fmt.Errorf("FatSecret client: read matching FatSecret diary entry %d for day %d: %w", link.id, day, err)
			}
			response.Foods = append(response.Foods, Food{
				FoodID: entry.FoodID,
				Name:   entry.Name,
				Brand:  brand,
			})
		}
	}

	return response, nil
}

var ErrCustomFoodNotFound = errors.New("FatSecret private custom food not found")

var ErrCreateUnconfirmed = errors.New("FatSecret custom food creation outcome is unknown")

type CreateCustomFoodRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	Name       string
	Serving    string
	Grams      *float64
	Calories   float64
	Protein    float64
	Fat        float64
	Carbs      float64
	Fields     foodfields.Details
}

type CreateCustomFoodResponse struct {
	FoodID int64
}

// CreateCustomFood reads existing ids from GET /Diary.aspx?pa=fj, then opens
// and POSTs the private food form at /Diary.aspx?pa=fjcr. It verifies the new rid in its fjcr editor.
func (c *Client) CreateCustomFood(ctx context.Context, request CreateCustomFoodRequest) (CreateCustomFoodResponse, error) {
	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	day := diaryDay(request.Day)
	diary := day.diaryURL()
	before, err := pageClient.getCustomFoodIDs(ctx, diary)
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret client: read existing FatSecret custom foods before saving: %w", err)
	}

	formPage, err := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    day.url(url.Values{"pa": {"fjcr"}}),
	})
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret client: load FatSecret custom food form (/Diary.aspx, pa=fjcr): %w", err)
	}
	form, saveURL, err := formPage.newCustomFoodForm(request.Day)
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret client: validate new private food editor on FatSecret day %d: %w", day, err)
	}

	fields := form.newCustomFoodFields(request)
	changes, err := form.customFoodFieldChanges(request.Fields.Normalized(), fields, request.Grams, true)
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret client: prepare fields for FatSecret food %q: %w", request.Name, err)
	}
	maps.Copy(fields, changes)

	savePage, err := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodPost,
		URL:    saveURL,
		Form:   fields,
	})
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret /Diary.aspx?pa=fjcr on day %d: submit private food: %w", request.Day, errors.Join(ErrCreateUnconfirmed, err))
	}

	var foodID int64
	if savePage.address.Query().Get("pa") == "fjcr" || savePage.address.Query().Get("pa") == "fjrd" {
		foodID, _ = strconv.ParseInt(savePage.address.Query().Get("rid"), 10, 64)
	}
	if foodID <= 0 || before[foodID] {
		after, err := pageClient.getCustomFoodIDs(ctx, diary)
		if err != nil {
			return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret diary on day %d: find newly created private food: %w", request.Day, errors.Join(ErrCreateUnconfirmed, err))
		}
		foodID = after.addedSince(before)
	}
	if foodID <= 0 {
		return CreateCustomFoodResponse{}, ErrCreateUnconfirmed
	}

	saved, err := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    day.customFoodURL(foodID),
	})
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("FatSecret private food %d: reload editor after creation: %w", foodID, errors.Join(ErrCreateUnconfirmed, err))
	}
	result, err := saved.verifyCreatedFood(foodID, request, changes)
	if err != nil {
		return result, fmt.Errorf("FatSecret client: verify newly created FatSecret food %d: %w", foodID, err)
	}

	return result, nil
}

type ListCustomFoodsRequest struct {
	AuthCookie   fatsecretcookie.Auth
	Day          int64
	Query        string
	IncludeBrand bool
}

type ListCustomFoodsResponse struct {
	Foods []Food
}

func (request *ListCustomFoodsRequest) normalize() {
	request.Query = strings.ToLower(strings.TrimSpace(request.Query))
}

// ListCustomFoods reads the rows with private-food editor links on GET /Diary.aspx?pa=fj.
func (c *Client) ListCustomFoods(ctx context.Context, request ListCustomFoodsRequest) (ListCustomFoodsResponse, error) {
	request.normalize()

	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return ListCustomFoodsResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	page, err := pageClient.getDiaryPage(ctx, diaryDay(request.Day).diaryURL())
	if err != nil {
		return ListCustomFoodsResponse{}, fmt.Errorf("FatSecret client: load FatSecret My Custom Foods for day %d: %w", request.Day, err)
	}

	if !request.IncludeBrand {
		return ListCustomFoodsResponse{Foods: page.customFoods(request.Query)}, nil
	}

	foods := make([]Food, 0)
	for _, item := range page.customFoods("") {
		editor, err := pageClient.fetchPage(ctx, fetchPageRequest{
			Method: http.MethodGet,
			URL:    diaryDay(request.Day).customFoodURL(item.FoodID),
		})
		if err != nil {
			return ListCustomFoodsResponse{}, fmt.Errorf("FatSecret client: open brand editor for FatSecret food %d: %w", item.FoodID, err)
		}
		form, err := editor.customFoodEditor(item.FoodID)
		if err != nil {
			return ListCustomFoodsResponse{}, fmt.Errorf("FatSecret client: read brand editor for FatSecret food %d: %w", item.FoodID, err)
		}
		item.Brand = strings.TrimSpace(form.Find(`input[name="manufacturerName"]`).AttrOr("value", ""))
		if strings.Contains(strings.ToLower(item.Brand+" "+item.Name), request.Query) {
			foods = append(foods, item)
		}
	}

	return ListCustomFoodsResponse{Foods: foods}, nil
}

type CustomFoodDetails struct {
	FoodID   int64
	Name     string
	Serving  string
	Grams    *float64
	Calories float64
	Protein  float64
	Fat      float64
	Carbs    float64
	Fields   *foodfields.Details
}

type UpdateCustomFoodRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	FoodID     int64
	Name       *string
	Serving    *string
	Grams      *float64
	Calories   *float64
	Protein    *float64
	Fat        *float64
	Carbs      *float64
	Fields     foodfields.Details
}

func (request *UpdateCustomFoodRequest) ValidateAndNormalize() error {
	request.Fields = request.Fields.Normalized()
	if request.Name != nil {
		request.Name = new(strings.TrimSpace(*request.Name))
	}
	if request.Serving != nil {
		request.Serving = new(strings.TrimSpace(*request.Serving))
	}

	for _, field := range []*string{request.Name, request.Serving} {
		if field != nil && *field == "" {
			return requesterror.Message("food name and serving must not be empty")
		}
	}
	for _, value := range []*float64{request.Calories, request.Protein, request.Fat, request.Carbs} {
		if value != nil && (*value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0)) {
			return requesterror.Message("nutrition values must be finite nonnegative numbers")
		}
	}
	if request.Grams != nil && (*request.Grams <= 0 || math.IsNaN(*request.Grams) || math.IsInf(*request.Grams, 0)) {
		return requesterror.Message("private food grams must be positive and finite")
	}

	return nil
}

type UpdateCustomFoodResponse struct {
	Food CustomFoodDetails
}

// UpdateCustomFood opens the private editor linked from GET /Diary.aspx?pa=fj,
// POSTs action=Save to /Diary.aspx?pa=fjcr, then reopens the editor to verify the fields.
func (c *Client) UpdateCustomFood(ctx context.Context, request UpdateCustomFoodRequest) (UpdateCustomFoodResponse, error) {
	err := request.ValidateAndNormalize()
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: validate FatSecret UpdateCustomFood request: %w", err)
	}

	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	diary := diaryDay(request.Day).diaryURL()
	editor := diaryDay(request.Day).customFoodURL(request.FoodID)
	lookup := getPrivateFoodFormRequest{
		DiaryURL:  diary,
		EditorURL: editor,
		FoodID:    request.FoodID,
	}
	form, err := pageClient.getPrivateFoodForm(ctx, lookup)
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: open editor for FatSecret private food %d: %w", request.FoodID, err)
	}

	postURL, err := form.postURL(editor)
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: validate POST form for FatSecret private food %d: %w", request.FoodID, err)
	}
	fields, expectedFood, err := form.customFoodUpdate(request)
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: prepare fields for FatSecret private food %d: %w", request.FoodID, err)
	}

	changes, err := form.customFoodFieldChanges(request.Fields, fields, request.Grams, false)
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: prepare additional fields for FatSecret private food %d: %w", request.FoodID, err)
	}
	maps.Copy(fields, changes)
	if request.Fields.ServingAmount != nil || request.Fields.ServingUnit != nil {
		expectedFood.Grams = nil
		if fields.Get("servingAmountUnit") == "g" && fields.Get("servingAmount") != "" {
			grams, err := parseAmount(fields.Get("servingAmount"))
			if err != nil {
				return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: prepare serving weight for FatSecret private food %d: %w", request.FoodID, err)
			}
			expectedFood.Grams = &grams
		}
	}

	_, writeErr := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodPost,
		URL:    postURL,
		Form:   fields,
	})

	var savedForm *editorForm
	if changes.Get("sharing") == "0" {
		var page htmlPage
		page, err = pageClient.fetchPage(ctx, fetchPageRequest{
			Method: http.MethodGet,
			URL:    editor,
		})
		if err == nil {
			savedForm, err = page.customFoodEditor(request.FoodID)
		}
	} else {
		savedForm, err = pageClient.getPrivateFoodForm(ctx, lookup)
	}
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: verify editor after update of FatSecret private food %d: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, writeErr, err))
	}
	err = savedForm.verifyCustomFoodFields(changes)
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: verify additional fields for FatSecret food %d: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, writeErr, err))
	}
	savedFood, err := savedForm.customFood(request.FoodID)
	if err != nil || !savedFood.equal(expectedFood) {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret client: verify saved fields for FatSecret private food %d: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, writeErr, err))
	}

	details, err := savedForm.savedFoodFields()
	if err != nil {
		return UpdateCustomFoodResponse{}, fmt.Errorf("FatSecret food %d: read saved details: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, err))
	}
	savedFood.Fields = &details

	return UpdateCustomFoodResponse{Food: savedFood}, nil
}

type DeleteCustomFoodRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	FoodID     int64
}

type DeleteCustomFoodResponse struct {
	Deleted bool
}

// DeleteCustomFood submits the private editor's Delete action and verifies removal from My Custom Foods.
func (c *Client) DeleteCustomFood(ctx context.Context, request DeleteCustomFoodRequest) (DeleteCustomFoodResponse, error) {
	if request.FoodID <= 0 {
		return DeleteCustomFoodResponse{}, requesterror.Message("food_id must be positive")
	}

	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return DeleteCustomFoodResponse{}, fmt.Errorf("FatSecret client: prepare FatSecret client for deleting private food %d: %w", request.FoodID, err)
	}

	day := diaryDay(request.Day)
	diary := day.diaryURL()
	editor := day.customFoodURL(request.FoodID)
	form, err := pageClient.getPrivateFoodForm(ctx, getPrivateFoodFormRequest{
		DiaryURL:  diary,
		EditorURL: editor,
		FoodID:    request.FoodID,
	})
	if err != nil {
		return DeleteCustomFoodResponse{}, fmt.Errorf("FatSecret client: open editor before deleting FatSecret private food %d: %w", request.FoodID, err)
	}
	if form.Find(`a[href="#"][onclick="submitForm('foodForm', 'delete'); return false;"]`).Length() != 1 {
		return DeleteCustomFoodResponse{}, requesterror.Message("FatSecret does not offer a delete action for this private food")
	}

	postURL, err := form.postURL(editor)
	if err != nil {
		return DeleteCustomFoodResponse{}, fmt.Errorf("FatSecret client: validate delete form for FatSecret private food %d: %w", request.FoodID, err)
	}
	fields := form.defaults()
	fields.Set("action", "delete")
	_, writeErr := pageClient.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodPost,
		URL:    postURL,
		Form:   fields,
	})

	page, err := pageClient.getDiaryPage(ctx, diary)
	if err != nil {
		return DeleteCustomFoodResponse{}, fmt.Errorf("FatSecret client: verify deletion of FatSecret private food %d: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, writeErr, err))
	}
	if !page.signedIn() {
		return DeleteCustomFoodResponse{}, fmt.Errorf("FatSecret client: verify signed-in diary after deleting FatSecret private food %d: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, writeErr, ErrSessionExpired))
	}
	ids, err := page.customFoodIDs()
	if err != nil || ids[request.FoodID] {
		return DeleteCustomFoodResponse{}, fmt.Errorf("FatSecret client: verify removal of FatSecret private food %d from My Custom Foods: %w", request.FoodID, errors.Join(ErrWriteUnconfirmed, writeErr, err))
	}

	return DeleteCustomFoodResponse{Deleted: true}, nil
}

func (food CustomFoodDetails) equal(expected CustomFoodDetails) bool {
	foodGrams, expectedGrams := food.Grams, expected.Grams
	if (foodGrams == nil) != (expectedGrams == nil) || (foodGrams != nil && *foodGrams != *expectedGrams) {
		return false
	}
	food.Grams, expected.Grams = nil, nil

	return food == expected
}

type Portion struct {
	ID    int64
	Label string
	Grams bool
}

type ListFoodPortionsRequest struct {
	AuthCookie fatsecretcookie.Auth
	Day        int64
	FoodID     int64
}

type ListFoodPortionsResponse struct {
	FoodID   int64
	Name     string
	Portions []Portion
}

// ListFoodPortions reads the serving options on GET /Diary.aspx?pa=fjrd for the requested rid.
func (c *Client) ListFoodPortions(ctx context.Context, request ListFoodPortionsRequest) (ListFoodPortionsResponse, error) {
	pageClient, err := c.newPageClient(request.AuthCookie)
	if err != nil {
		return ListFoodPortionsResponse{}, fmt.Errorf("FatSecret HTTP client: open authenticated page session: %w", err)
	}

	foodURL := diaryDay(request.Day).portionsURL(request.FoodID)
	portions, err := pageClient.getPortions(ctx, getPortionsRequest{
		URL:    foodURL,
		FoodID: request.FoodID,
	})
	if err != nil {
		return ListFoodPortionsResponse{}, fmt.Errorf("FatSecret client: list portions for FatSecret food %d: %w", request.FoodID, err)
	}

	return portions, nil
}

type pageClient struct {
	http        *req.Client
	httpTimeout time.Duration
}

func (c *Client) newPageClient(authCookie fatsecretcookie.Auth) (*pageClient, error) {
	if authCookie != "" && !authCookie.Valid() {
		return nil, errors.New("invalid .FSASPXAUTH cookie for FatSecret request")
	}

	// Clone gives each session its own cookie jar. All sessions share the rate limiter and connection pool.
	client := c.baseHTTPClient.Clone()
	httpClient := client.GetClient()
	httpClient.Transport = c.transport
	if authCookie != "" {
		httpClient.Jar.SetCookies(&url.URL{Scheme: "https", Host: fatSecretHost}, []*http.Cookie{{
			Name:   fatsecretcookie.Name,
			Value:  string(authCookie),
			Secure: true,
			Path:   "/",
		}})
	}

	return &pageClient{
		http:        client,
		httpTimeout: c.httpTimeout,
	}, nil
}

type fetchPageRequest struct {
	Method string
	URL    *url.URL
	Form   url.Values
}

func (c *pageClient) fetchPage(ctx context.Context, request fetchPageRequest) (htmlPage, error) {
	if !isURL(request.URL) {
		return htmlPage{}, errUnexpectedPage
	}

	if c.httpTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, c.httpTimeout, errHTTPTimeout)
		defer cancel()
	}

	httpRequest := c.http.R().SetContext(ctx)
	if request.Method == http.MethodPost {
		httpRequest.SetFormDataFromValues(request.Form).
			SetHeader("Origin", "https://"+fatSecretHost).
			SetHeader("Referer", request.URL.String())
	}

	result, err := httpRequest.Send(request.Method, request.URL.String())
	if result != nil && result.Response != nil && result.Body != nil {
		defer result.Body.Close()
	}
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return htmlPage{}, fmt.Errorf("FatSecret client: %s request to FatSecret failed: %w", request.Method, err)
	}

	response := result.Response
	location, locationErr := response.Location()
	status := response.StatusCode
	if response.Request.URL.Path == "/Auth.aspx" || (locationErr == nil && location.Path == "/Auth.aspx") ||
		status == http.StatusUnauthorized || status == http.StatusForbidden {
		return htmlPage{}, ErrSessionExpired
	}
	if status == http.StatusTooManyRequests {
		return htmlPage{}, errRateLimited
	}
	if status < 200 || status >= 300 {
		return htmlPage{}, fmt.Errorf("%s request to FatSecret returned HTTP %d", request.Method, status)
	}

	body := &io.LimitedReader{R: response.Body, N: maxPageBytes + 1}
	doc, err := goquery.NewDocumentFromReader(body)
	if err != nil {
		return htmlPage{}, errUnexpectedPage
	}
	if body.N == 0 {
		return htmlPage{}, fmt.Errorf("FatSecret client: %s response from FatSecret exceeds %d bytes: %w", request.Method, maxPageBytes, errUnexpectedPage)
	}
	if doc.Find("input[name$='Logincontrol1$Name']").Length() > 0 {
		return htmlPage{}, ErrSessionExpired
	}

	return htmlPage{document: doc, address: response.Request.URL}, nil
}

func (c *pageClient) getDiaryPage(ctx context.Context, diary *url.URL) (diaryPage, error) {
	day := diary.Query().Get("dt")
	page, err := c.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    diary,
	})
	if err != nil {
		return diaryPage{}, fmt.Errorf("FatSecret client: load FatSecret diary for day %s (/Diary.aspx, pa=fj): %w", day, err)
	}

	query := page.address.Query()
	finalDay := query.Get("dt")
	if page.address.Path != "/Diary.aspx" || query.Get("pa") != "fj" || (finalDay != "" && finalDay != day) {
		return diaryPage{}, fmt.Errorf("FatSecret client: validate FatSecret diary page for day %s: %w", day, errUnexpectedPage)
	}

	return diaryPage{htmlPage: page, day: day}, nil
}

func (c *pageClient) getEntryLinks(ctx context.Context, diary *url.URL) (diaryEntryLinks, error) {
	day := diary.Query().Get("dt")
	page, err := c.getDiaryPage(ctx, diary)
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: load FatSecret diary entry links for day %s: %w", day, err)
	}

	links, err := page.entryLinks()
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: read entries in FatSecret diary for day %s: %w", day, err)
	}

	return links, nil
}

func (c *pageClient) getEntryForm(ctx context.Context, address *url.URL) (*editorForm, error) {
	page, err := c.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    address,
	})
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: load FatSecret diary entry form (pa=fjrd): %w", err)
	}
	if page.address.Path == "/Default.aspx" && page.address.Query().Get("pa") == "m" {
		return nil, errEntryEditorUnavailable
	}

	form, err := page.diaryForm()
	if err != nil || form.query.Get("eid") != address.Query().Get("eid") || form.query.Get("dt") != address.Query().Get("dt") {
		return nil, errUnexpectedPage
	}

	return form, nil
}

func (c *pageClient) getEntry(ctx context.Context, address *url.URL) (DiaryEntry, error) {
	form, err := c.getEntryForm(ctx, address)
	if err != nil {
		return DiaryEntry{}, fmt.Errorf("FatSecret client: open FatSecret diary entry form: %w", err)
	}
	entry, err := form.diaryEntry()
	if err != nil {
		return DiaryEntry{}, fmt.Errorf("FatSecret client: read fields in the FatSecret diary entry form: %w", err)
	}

	return entry, nil
}

type getPortionsRequest struct {
	URL    *url.URL
	FoodID int64
}

func (c *pageClient) getPortions(ctx context.Context, request getPortionsRequest) (ListFoodPortionsResponse, error) {
	page, err := c.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    request.URL,
	})
	if err != nil {
		return ListFoodPortionsResponse{}, fmt.Errorf("FatSecret client: load portion form (/Diary.aspx, pa=fjrd): %w", err)
	}
	form, err := page.diaryForm()
	if err != nil || form.query.Get("rid") != strconv.FormatInt(request.FoodID, 10) {
		return ListFoodPortionsResponse{}, errUnexpectedPage
	}
	portions, err := form.portions(request.FoodID)
	if err != nil {
		return ListFoodPortionsResponse{}, fmt.Errorf("FatSecret client: read portions for FatSecret food %d: %w", request.FoodID, err)
	}

	return portions, nil
}

func (c *pageClient) getCustomFoodIDs(ctx context.Context, diary *url.URL) (diaryIDs, error) {
	page, err := c.getDiaryPage(ctx, diary)
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: load custom foods for FatSecret day %s (/Diary.aspx, pa=fj): %w", diary.Query().Get("dt"), err)
	}

	ids, err := page.customFoodIDs()
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: read private food IDs in FatSecret diary: %w", err)
	}

	return ids, nil
}

type getPrivateFoodFormRequest struct {
	DiaryURL  *url.URL
	EditorURL *url.URL
	FoodID    int64
}

func (c *pageClient) getPrivateFoodForm(ctx context.Context, request getPrivateFoodFormRequest) (*editorForm, error) {
	ids, err := c.getCustomFoodIDs(ctx, request.DiaryURL)
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: find private food %d in FatSecret My Custom Foods: %w", request.FoodID, err)
	}
	if !ids[request.FoodID] {
		return nil, fmt.Errorf("FatSecret client: open FatSecret private food %d for day %s: %w", request.FoodID, request.DiaryURL.Query().Get("dt"), ErrCustomFoodNotFound)
	}

	page, err := c.fetchPage(ctx, fetchPageRequest{
		Method: http.MethodGet,
		URL:    request.EditorURL,
	})
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: load FatSecret private food %d editor (/Diary.aspx, pa=fjcr): %w", request.FoodID, err)
	}
	form, err := page.privateFoodForm(request.FoodID)
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: read editor for FatSecret private food %d: %w", request.FoodID, err)
	}

	return form, nil
}

// htmlPage keeps the response URL alongside its document for resolving form actions and links.
type htmlPage struct {
	document *goquery.Document
	address  *url.URL
}

// diaryPage is the overview at Diary.aspx?pa=fj. Entry links must match the requested day.
type diaryPage struct {
	htmlPage
	day string
}

func (page diaryPage) signedIn() bool {
	return page.document.Find("a[href*=\"/Default.aspx?pa=so\"]").Length() > 0
}

type diaryEntryLink struct {
	id       int64
	name     string
	meal     string
	portion  string
	calories *float64
	protein  *float64
	fat      *float64
	carbs    *float64
}

type diaryEntryLinks []diaryEntryLink

type diaryIDs map[int64]bool

// addedSince returns zero when the new item cannot be identified uniquely.
func (ids diaryIDs) addedSince(before diaryIDs) int64 {
	var addedID int64
	for id := range ids {
		if before[id] {
			continue
		}
		if addedID != 0 {
			return 0
		}
		addedID = id
	}

	return addedID
}

func (links diaryEntryLinks) ids() diaryIDs {
	ids := make(diaryIDs, len(links))
	for _, link := range links {
		ids[link.id] = true
	}

	return ids
}

func (links diaryEntryLinks) contains(id int64) bool {
	return slices.ContainsFunc(links, func(entry diaryEntryLink) bool { return entry.id == id })
}

func (page diaryPage) entryLinks() (diaryEntryLinks, error) {
	seen := make(map[int64]bool)
	var links []diaryEntryLink
	columns := page.document.Find(".foodsNutritionTbl td.main").First().Parent().ChildrenFiltered("td.main")
	for _, anchor := range page.document.Find(`a[href*="pa=fjrd"][href*="eid="]`).EachIter() {
		link := page.diaryLink(anchor)
		if link == nil {
			return nil, fmt.Errorf("FatSecret client: validate FatSecret diary entry link for day %s: %w", page.day, errUnexpectedPage)
		}

		query := link.Query()
		entryID, err := strconv.ParseInt(query.Get("eid"), 10, 64)
		if err != nil || entryID <= 0 || query.Get("pa") != "fjrd" || query.Get("dt") != page.day {
			return nil, fmt.Errorf("FatSecret client: validate FatSecret diary entry link for day %s: %w", page.day, errUnexpectedPage)
		}

		name := strings.TrimSpace(anchor.Text())
		if !seen[entryID] {
			row := anchor.Closest("tr")
			mealHeading := row.Closest("table.foodsTbl").Find("td.greytitlex").First().Text()
			meal := strings.ToLower(strings.TrimSpace(mealHeading))
			if meal == "snacks/other" {
				meal = "other"
			}
			if _, ok := mealIDs[meal]; !ok {
				meal = ""
			}

			entry := diaryEntryLink{
				id:      entryID,
				name:    name,
				meal:    meal,
				portion: strings.TrimSpace(anchor.NextFiltered(".smallText").Text()),
			}
			cells := row.ChildrenFiltered("td.normal")
			if columns.Length() == cells.Length() {
				for i, column := range columns.EachIter() {
					value, err := parseAmount(strings.TrimSpace(cells.Eq(i).Text()))
					if err != nil {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(column.Text())) {
					case "fat":
						entry.fat = &value
					case "carbs":
						entry.carbs = &value
					case "prot", "protein":
						entry.protein = &value
					case "cals", "calories":
						entry.calories = &value
					}
				}
			}
			links = append(links, entry)
			seen[entryID] = true
		}
	}

	return links, nil
}

func (page diaryPage) canDeleteEntry(id int64) (bool, error) {
	entryID := strconv.FormatInt(id, 10)
	var foundEntry, foundDeleteAction bool
	for _, anchor := range page.document.Find(`a[href*="eid="]`).EachIter() {
		link := page.diaryLink(anchor)
		if link == nil {
			continue
		}
		query := link.Query()
		if query.Get("eid") != entryID || query.Get("dt") != page.day {
			continue
		}
		foundEntry = foundEntry || query.Get("pa") == "fjrd"
		foundDeleteAction = foundDeleteAction || query.Get("pa") == "fj" && query.Get("action") == "deleteentry"
	}

	if foundEntry != foundDeleteAction {
		return false, fmt.Errorf("FatSecret client: locate delete action for FatSecret diary entry %d on day %s: %w", id, page.day, errUnexpectedPage)
	}

	return foundEntry, nil
}

func (page diaryPage) customFoods(query string) []Food {
	seen := make(map[int64]bool)
	foods := make([]Food, 0)
	for _, anchor := range page.document.Find(`a[href*="pa=fjrd"][href*="rid="][href*="entryname="]`).EachIter() {
		link := page.diaryLink(anchor)
		if link == nil {
			continue
		}
		parameters := link.Query()
		foodID, err := strconv.ParseInt(parameters.Get("rid"), 10, 64)
		name := strings.TrimSpace(anchor.Text())
		if err != nil || foodID <= 0 || seen[foodID] || name == "" || !strings.Contains(strings.ToLower(name), query) {
			continue
		}

		// The named diary link and the matching edit link share one custom-food row.
		var editable bool
		for _, edit := range anchor.Closest("tr").Find(`a[href*="pa=fjcr"][href*="rid="]`).EachIter() {
			editURL := page.diaryLink(edit)
			if editURL != nil &&
				editURL.Query().Get("pa") == "fjcr" && editURL.Query().Get("rid") == parameters.Get("rid") {
				editable = true
				break
			}
		}
		if editable && parameters.Get("pa") == "fjrd" && parameters.Get("eid") == "" {
			foods = append(foods, Food{
				FoodID: foodID,
				Name:   name,
			})
			seen[foodID] = true
		}
	}

	return foods
}

func (page diaryPage) customFoodIDs() (diaryIDs, error) {
	ids := make(map[int64]bool)
	for _, link := range page.document.Find(`a[href*="pa=fjcr"][href*="rid="]`).EachIter() {
		parsed := page.diaryLink(link)
		if parsed == nil || parsed.Query().Get("pa") != "fjcr" {
			return nil, errUnexpectedPage
		}
		id, err := strconv.ParseInt(parsed.Query().Get("rid"), 10, 64)
		if err != nil || id <= 0 {
			return nil, errUnexpectedPage
		}
		ids[id] = true
	}

	return ids, nil
}

func (page diaryPage) diaryLink(anchor *goquery.Selection) *url.URL {
	href, ok := anchor.Attr("href")
	if !ok {
		return nil
	}
	link, err := page.address.Parse(href)
	if err != nil || !isURL(link) || link.Path != "/Diary.aspx" {
		return nil
	}

	return link
}

func (page htmlPage) diaryForm() (*editorForm, error) {
	form := page.document.Find("form#updateForm")
	action, ok := form.Attr("action")
	if form.Length() != 1 || !ok {
		return nil, errUnexpectedPage
	}

	formURL, err := page.address.Parse(action)
	if err != nil || !isURL(formURL) || formURL.Path != "/Diary.aspx" || formURL.Query().Get("pa") != "fjrd" {
		return nil, errUnexpectedPage
	}

	return &editorForm{
		Selection: form,
		pageURL:   page.address,
		query:     formURL.Query(),
	}, nil
}

func (page htmlPage) newCustomFoodForm(day int64) (editorForm, *url.URL, error) {
	form := editorForm{Selection: page.document.Find("#foodForm"), pageURL: page.address}
	action, ok := form.Attr("action")
	if form.Length() != 1 || !ok {
		return editorForm{}, nil, errUnexpectedPage
	}
	saveURL, err := page.address.Parse(action)
	if err != nil || !isURL(saveURL) || saveURL.Path != "/Diary.aspx" ||
		saveURL.Query().Get("pa") != "fjcr" || saveURL.Query().Get("dt") != strconv.FormatInt(day, 10) ||
		saveURL.Query().Get("rid") != "" ||
		form.Find(`input[name="manufacturerType"][value="0"]`).Length() != 1 ||
		form.Find(`input[name="sharing"][id="sharing_private"][value="2"]`).Length() != 1 {
		return editorForm{}, nil, errUnexpectedPage
	}

	return form, saveURL, nil
}

func (page htmlPage) privateFoodForm(id int64) (*editorForm, error) {
	form, err := page.customFoodEditor(id)
	if err != nil {
		return nil, fmt.Errorf("FatSecret client: open editor for private FatSecret food %d: %w", id, err)
	}
	if form.Find("#sharing_private[checked]").Length() != 1 {
		return nil, fmt.Errorf("FatSecret client: validate private editor for FatSecret food %d: %w", id, errUnexpectedPage)
	}

	return form, nil
}

func (page htmlPage) customFoodEditor(id int64) (*editorForm, error) {
	if page.address.Path != "/Diary.aspx" || page.address.Query().Get("pa") != "fjcr" || page.address.Query().Get("rid") != strconv.FormatInt(id, 10) {
		return nil, fmt.Errorf("FatSecret client: validate editor address for FatSecret private food %d: %w", id, errUnexpectedPage)
	}

	form := page.document.Find("form#foodForm")
	if form.Length() != 1 {
		return nil, fmt.Errorf("FatSecret client: validate private editor for FatSecret food %d: %w", id, errUnexpectedPage)
	}

	return &editorForm{Selection: form, pageURL: page.address}, nil
}

func (page htmlPage) verifyCreatedFood(foodID int64, request CreateCustomFoodRequest, changes url.Values) (CreateCustomFoodResponse, error) {
	savedForm := page.document.Find("#foodForm")
	name, _ := savedForm.Find(`[name="title"]`).Attr("value")
	if strings.TrimSpace(name) != request.Name ||
		(changes.Get("sharing") != "0" && savedForm.Find("#sharing_private[checked]").Length() != 1) {
		return CreateCustomFoodResponse{FoodID: foodID}, ErrCreateUnconfirmed
	}

	form := editorForm{Selection: savedForm, pageURL: page.address}
	err := form.verifyCustomFoodFields(changes)
	if err != nil {
		return CreateCustomFoodResponse{FoodID: foodID}, fmt.Errorf("FatSecret private food %d: verify optional fields after creation: %w", foodID, errors.Join(ErrCreateUnconfirmed, err))
	}

	for field, expected := range map[string]float64{
		"energyPerPortion":       request.Calories,
		"proteinPerPortion":      request.Protein,
		"fatPerPortion":          request.Fat,
		"carbohydratePerPortion": request.Carbs,
	} {
		raw, _ := savedForm.Find(fmt.Sprintf(`[name="%s"]`, field)).Attr("value")
		value, err := parseAmount(raw)
		if err != nil || value != expected {
			return CreateCustomFoodResponse{FoodID: foodID}, fmt.Errorf("FatSecret private food %d: verify %s after creation: %w", foodID, field, errors.Join(ErrCreateUnconfirmed, err))
		}
	}

	return CreateCustomFoodResponse{FoodID: foodID}, nil
}

type editorForm struct {
	*goquery.Selection
	pageURL *url.URL
	query   url.Values
}

func (form *editorForm) defaults() url.Values {
	values := make(url.Values)
	for _, field := range form.Find("input[name], textarea[name], select[name]").EachIter() {
		_, disabled := field.Attr("disabled")
		if disabled {
			continue
		}
		name, _ := field.Attr("name")
		value, _ := field.Attr("value")
		fieldType, _ := field.Attr("type")
		switch {
		case field.Is("select"):
			option := field.Find("option[selected]").First()
			if option.Length() == 0 {
				option = field.Find("option").First()
			}
			value = option.AttrOr("value", option.Text())
		case field.Is("textarea"):
			value = field.Text()
		case fieldType == "radio" || fieldType == "checkbox":
			_, checked := field.Attr("checked")
			if !checked {
				continue
			}
		case fieldType == "submit" || fieldType == "button" || fieldType == "reset":
			continue
		}
		values.Add(name, value)
	}

	return values
}

func (form *editorForm) postURL(expectedURL *url.URL) (*url.URL, error) {
	rawAction, ok := form.Attr("action")
	if !ok || !strings.EqualFold(form.AttrOr("method", ""), http.MethodPost) {
		return nil, errUnexpectedPage
	}

	action, err := form.pageURL.Parse(rawAction)
	if err != nil || !isURL(action) || action.Path != expectedURL.Path || action.Fragment != "" {
		return nil, errUnexpectedPage
	}

	query, err := url.ParseQuery(action.RawQuery)
	if err != nil || !maps.EqualFunc(query, expectedURL.Query(), slices.Equal) {
		return nil, fmt.Errorf("FatSecret client: validate FatSecret editor POST parameters: %w", errUnexpectedPage)
	}

	return action, nil
}

func isGramPortion(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "g", "gram", "grams":
		return true
	default:
		return false
	}
}

func (form *editorForm) portions(foodID int64) (ListFoodPortionsResponse, error) {
	name, ok := form.Find(`[name="entryname"]`).Attr("value")
	if !ok {
		return ListFoodPortionsResponse{}, errUnexpectedPage
	}

	item := ListFoodPortionsResponse{FoodID: foodID, Name: name}
	selectPortion := form.Find(`select[name="portionid"]`)
	if selectPortion.Length() == 0 {
		item.Portions = []Portion{{ID: 0, Label: "serving"}}
		return item, nil
	}
	for _, option := range selectPortion.Find("option[value]").EachIter() {
		rawID, _ := option.Attr("value")
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil {
			return ListFoodPortionsResponse{}, errUnexpectedPage
		}
		label := strings.TrimSpace(option.Text())
		item.Portions = append(item.Portions, Portion{
			ID:    id,
			Label: label,
			Grams: isGramPortion(label),
		})
	}
	if len(item.Portions) == 0 {
		return ListFoodPortionsResponse{}, errUnexpectedPage
	}

	return item, nil
}

func (form *editorForm) foodBrand() string {
	return strings.TrimSpace(form.Closest("html").Find("h1").First().SiblingsFiltered("h2.manufacturer").Text())
}

func (form *editorForm) diaryEntry() (DiaryEntry, error) {
	entryID, _ := strconv.ParseInt(form.query.Get("eid"), 10, 64)
	foodID, _ := strconv.ParseInt(form.query.Get("rid"), 10, 64)
	name, hasName := form.Find(`[name="entryname"]`).Attr("value")
	rawAmount, hasAmount := form.Find(`[name="portionamount"]`).Attr("value")
	amount, err := parseAmount(rawAmount)
	if !hasName || !hasAmount || err != nil || entryID <= 0 || foodID <= 0 {
		return DiaryEntry{}, errUnexpectedPage
	}

	mealID, _ := form.Find(`select[name="meal"] option[selected]`).Attr("value")
	entry := DiaryEntry{EntryID: entryID, FoodID: foodID, Name: strings.TrimSpace(name), Amount: amount}
	for meal, id := range mealIDs {
		if id == mealID {
			entry.Meal = meal
		}
	}
	if entry.Meal == "" {
		return DiaryEntry{}, errUnexpectedPage
	}

	options := form.Find(`select[name="portionid"] option[value]`)
	if options.Length() > 0 {
		option := options.Filter("[selected]").First()
		if option.Length() == 0 {
			option = options.First()
		}
		rawPortion, _ := option.Attr("value")
		entry.PortionID, err = strconv.ParseInt(rawPortion, 10, 64)
		if err != nil {
			return DiaryEntry{}, errUnexpectedPage
		}
	}

	return entry, nil
}

func (form *editorForm) entryUpdate(request UpdateDiaryEntryRequest, currentEntry DiaryEntry) (url.Values, DiaryEntry, error) {
	fields := form.defaults()
	expectedEntry := currentEntry
	if request.Name != nil {
		expectedEntry.Name = *request.Name
		fields.Set("entryname", expectedEntry.Name)
	}
	if request.Meal != nil {
		mealID := mealIDs[*request.Meal]
		expectedEntry.Meal = *request.Meal
		fields.Set("meal", mealID)
	}
	if request.Amount != nil {
		expectedEntry.Amount = *request.Amount
		fields.Set("portionamount", strconv.FormatFloat(expectedEntry.Amount, 'f', -1, 64))
	}
	if request.PortionID != nil {
		expectedEntry.PortionID = *request.PortionID
	}
	if request.PortionID != nil || request.Amount != nil {
		options := form.Find(`select[name="portionid"] option[value]`)
		portionID := strconv.FormatInt(expectedEntry.PortionID, 10)
		if options.Length() > 0 {
			option := options.Filter(`[value="` + portionID + `"]`)
			if option.Length() != 1 || option.Is("[disabled]") {
				return nil, DiaryEntry{}, requesterror.Message("portion_id does not identify an available serving")
			}
			if isGramPortion(option.Text()) && math.Trunc(expectedEntry.Amount) != expectedEntry.Amount {
				return nil, DiaryEntry{}, requesterror.Message("gram quantities must be whole numbers")
			}
			fields.Set("portionid", portionID)
		} else if expectedEntry.PortionID != 0 {
			return nil, DiaryEntry{}, requesterror.Message("portion_id must be zero for this food")
		}
	}

	fields.Set("action", "Save")

	return fields, expectedEntry, nil
}

func (form *editorForm) newCustomFoodFields(request CreateCustomFoodRequest) url.Values {
	decimal := func(value float64) string { return strconv.FormatFloat(value, 'f', -1, 64) }
	data := form.defaults()
	data.Set("manufacturerType", "0")
	data.Set("manufacturerName", "")
	data.Set("sharing", "2")
	data.Set("action", "Save")
	data.Set("title", request.Name)
	data.Set("servingSize", request.Serving)
	data.Set("servingAmount", "")
	if request.Grams != nil {
		data.Set("servingAmount", decimal(*request.Grams))
		data.Set("servingAmountUnit", "g")
	}
	data.Set("energyPerPortion", decimal(request.Calories))
	data.Set("proteinPerPortion", decimal(request.Protein))
	data.Set("fatPerPortion", decimal(request.Fat))
	data.Set("carbohydratePerPortion", decimal(request.Carbs))

	return data
}

var brandTypes = map[string]string{
	"custom":       "0",
	"manufacturer": "1",
	"restaurant":   "2",
	"supermarket":  "3",
	"brewer":       "4",
}

var foodTags = map[string]string{
	"grains":              "foodGroup3",
	"vegetables_legumes":  "foodGroup4",
	"fruit":               "foodGroup5",
	"dairy":               "foodGroup6",
	"meat_fish":           "foodGroup7",
	"fats_oils":           "foodGroup8",
	"other":               "foodGroup9",
	"herbs_spices_sauces": "foodGroup10",
	"nuts_seeds":          "foodGroup11",
	"eggs":                "foodGroup12",
	"beverages":           "foodGroup13",
}

func numericFoodFields(details *foodfields.Details) map[string]**float64 {
	return map[string]**float64{
		"servingAmount":                &details.ServingAmount,
		"saturatedFatPerPortion":       &details.SaturatedFat,
		"transFatPerPortion":           &details.TransFat,
		"polyunsaturatedFatPerPortion": &details.PolyunsaturatedFat,
		"monounsaturatedFatPerPortion": &details.MonounsaturatedFat,
		"cholesterolPerPortion":        &details.Cholesterol,
		"sodiumPerPortion":             &details.Sodium,
		"fiberPerPortion":              &details.Fiber,
		"sugarPerPortion":              &details.Sugar,
		"addedSugarsPerPortion":        &details.AddedSugars,
		"vitaminDPerPortion":           &details.VitaminD,
		"calciumMgPerPortion":          &details.Calcium,
		"ironMgPerPortion":             &details.Iron,
		"potassiumPerPortion":          &details.Potassium,
		"vitaminAMcgPerPortion":        &details.VitaminA,
		"vitaminCMgPerPortion":         &details.VitaminC,
	}
}

func (form *editorForm) savedFoodFields() (foodfields.Details, error) {
	saved := form.defaults()
	var details foodfields.Details
	for name, field := range numericFoodFields(&details) {
		raw := strings.TrimSpace(saved.Get(name))
		if raw == "" {
			continue
		}
		value, err := parseAmount(raw)
		if err != nil {
			return foodfields.Details{}, fmt.Errorf("FatSecret client: read %s in saved FatSecret food editor: %w", name, err)
		}
		*field = &value
	}
	for name, field := range map[string]**string{
		"manufacturerName":  &details.BrandName,
		"longDescription":   &details.Notes,
		"servingAmountUnit": &details.ServingUnit,
		"vitaminDUnit":      &details.VitaminDUnit,
		"calciumUnit":       &details.CalciumUnit,
		"ironUnit":          &details.IronUnit,
		"potassiumUnit":     &details.PotassiumUnit,
	} {
		if saved.Has(name) {
			*field = new(strings.TrimSpace(saved.Get(name)))
		}
	}
	for label, code := range brandTypes {
		if saved.Get("manufacturerType") == code {
			details.BrandType = &label
		}
	}
	switch saved.Get("sharing") {
	case "0":
		details.Sharing = new("collaborative")
	case "2":
		details.Sharing = new("private")
	}
	for tag, name := range foodTags {
		if saved.Has(name) {
			details.Tags = append(details.Tags, tag)
		}
	}
	slices.Sort(details.Tags)

	return details, nil
}

func (form *editorForm) customFoodFieldChanges(
	details foodfields.Details,
	current url.Values,
	grams *float64,
	creating bool,
) (url.Values, error) {
	changes := make(url.Values)
	if details.Empty() {
		return changes, nil
	}
	if grams != nil && (details.ServingAmount != nil || details.ServingUnit != nil) {
		return nil, requesterror.Message("use grams or serving_amount and serving_unit")
	}

	if details.BrandType != nil {
		brandType, ok := brandTypes[*details.BrandType]
		if !ok {
			return nil, requesterror.Message("brand_type must be custom, manufacturer, restaurant, supermarket, or brewer")
		}
		changes.Set("manufacturerType", brandType)
	}
	if details.BrandName != nil {
		brand := *details.BrandName
		changes.Set("manufacturerName", brand)
		if details.BrandType == nil {
			if brand == "" {
				changes.Set("manufacturerType", "0")
			} else if current.Get("manufacturerType") == "0" || current.Get("manufacturerType") == "" {
				changes.Set("manufacturerType", "1")
			}
		}
	}
	brandType := current.Get("manufacturerType")
	if changes.Has("manufacturerType") {
		brandType = changes.Get("manufacturerType")
	}
	if brandType == "0" && details.BrandType != nil && details.BrandName == nil {
		changes.Set("manufacturerName", "")
	}
	brand := strings.TrimSpace(current.Get("manufacturerName"))
	if changes.Has("manufacturerName") {
		brand = changes.Get("manufacturerName")
	}
	if changes.Has("manufacturerType") || changes.Has("manufacturerName") {
		if (brandType == "" || brandType == "0") != (brand == "") {
			return nil, requesterror.Message("a branded food requires a brand name and a non-custom brand type")
		}
	}

	if details.Sharing != nil {
		switch *details.Sharing {
		case "private":
			changes.Set("sharing", "2")
		case "collaborative":
			if brandType == "" || brandType == "0" || brand == "" {
				return nil, requesterror.Message("collaborative sharing requires a branded food with a brand name. Set brand separately from name in this request")
			}
			changes.Set("sharing", "0")
		default:
			return nil, requesterror.Message("sharing must be private or collaborative")
		}
	}

	if details.ServingAmount != nil && *details.ServingAmount <= 0 {
		return nil, requesterror.Message("serving_amount must be positive")
	}
	if creating && details.ServingUnit != nil && details.ServingAmount == nil {
		return nil, requesterror.Message("serving_unit requires serving_amount for a new food")
	}
	if creating && details.ServingAmount != nil && details.ServingUnit == nil {
		changes.Set("servingAmountUnit", "g")
	}
	if details.ServingUnit != nil {
		if !slices.Contains([]string{"g", "ml", "oz"}, *details.ServingUnit) {
			return nil, requesterror.Message("serving_unit must be g, ml, or oz")
		}
		changes.Set("servingAmountUnit", *details.ServingUnit)
	}
	for name, unit := range map[string]*string{
		"vitaminDUnit":  details.VitaminDUnit,
		"calciumUnit":   details.CalciumUnit,
		"ironUnit":      details.IronUnit,
		"potassiumUnit": details.PotassiumUnit,
	} {
		if unit == nil {
			continue
		}
		if *unit != "mcg" && *unit != "mg" {
			return nil, requesterror.Message("vitamin D, calcium, iron, and potassium units must be mcg or mg")
		}
		changes.Set(name, *unit)
	}
	for name, field := range numericFoodFields(&details) {
		value := *field
		if value == nil {
			continue
		}
		if *value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0) {
			return nil, requesterror.Message("serving amounts and nutrition values must be finite and nonnegative")
		}
		changes.Set(name, strconv.FormatFloat(*value, 'f', -1, 64))
	}
	if details.Tags != nil {

		for _, name := range foodTags {
			changes[name] = nil
		}
		for _, tag := range details.Tags {
			name, ok := foodTags[tag]
			if !ok {
				return nil, requesterror.Message(fmt.Sprintf("unknown food tag %q", tag))
			}
			changes.Set(name, "true")
		}
	}
	if details.Notes != nil {
		changes.Set("longDescription", *details.Notes)
	}

	for name, values := range changes {
		control := form.Find(fmt.Sprintf("[name=%q]", name))
		if control.Length() == 0 {
			return nil, fmt.Errorf("FatSecret client: find field %s in the FatSecret food editor: %w", name, errUnexpectedPage)
		}
		if len(values) == 1 && (control.Is("select") || control.Is("input[type=radio]")) {
			options := control
			if control.Is("select") {
				options = control.Find("option")
			}
			if options.Filter(fmt.Sprintf("[value=%q]", values[0])).Length() != 1 {
				return nil, fmt.Errorf("FatSecret client: find option for %s in the FatSecret food editor: %w", name, errUnexpectedPage)
			}
		}
	}

	return changes, nil
}

func (form *editorForm) verifyCustomFoodFields(changes url.Values) error {
	if len(changes) == 0 {
		return nil
	}
	saved := form.defaults()
	for name := range changes {
		expected := changes.Get(name)
		actual := saved.Get(name)
		if name == "manufacturerName" || name == "longDescription" {
			actual = strings.TrimSpace(strings.ReplaceAll(actual, "\r\n", "\n"))
			expected = strings.ReplaceAll(expected, "\r\n", "\n")
		}
		if actual == expected {
			continue
		}
		if name == "servingAmount" || strings.HasSuffix(name, "PerPortion") {
			expectedNumber, expectedErr := parseAmount(expected)
			actualNumber, actualErr := parseAmount(actual)
			if expectedErr == nil && actualErr == nil && actualNumber == expectedNumber {
				continue
			}
		}

		return fmt.Errorf("FatSecret client: verify field %s in the saved FatSecret food editor: %w", name, errUnexpectedPage)
	}

	return nil
}

func (form *editorForm) customFood(id int64) (CustomFoodDetails, error) {
	fields := form.defaults()
	name := strings.TrimSpace(fields.Get("title"))
	serving := strings.TrimSpace(fields.Get("servingSize"))
	if name == "" || serving == "" {
		return CustomFoodDetails{}, fmt.Errorf("FatSecret client: read title and serving for FatSecret private food %d: %w", id, errUnexpectedPage)
	}

	response := CustomFoodDetails{
		FoodID:  id,
		Name:    name,
		Serving: serving,
	}
	for field, destination := range map[string]*float64{
		"energyPerPortion":       &response.Calories,
		"proteinPerPortion":      &response.Protein,
		"fatPerPortion":          &response.Fat,
		"carbohydratePerPortion": &response.Carbs,
	} {
		value, err := parseAmount(fields.Get(field))
		if err != nil {
			return CustomFoodDetails{}, fmt.Errorf("FatSecret client: read %s for FatSecret private food %d: %w", field, id, errUnexpectedPage)
		}
		*destination = value
	}

	rawAmount := strings.TrimSpace(fields.Get("servingAmount"))
	if fields.Get("servingAmountUnit") == "g" && rawAmount != "" {
		grams, err := parseAmount(rawAmount)
		if err != nil {
			return CustomFoodDetails{}, fmt.Errorf("FatSecret client: read serving weight for FatSecret private food %d: %w", id, errUnexpectedPage)
		}
		response.Grams = &grams
	}

	return response, nil
}

func (form *editorForm) customFoodUpdate(request UpdateCustomFoodRequest) (url.Values, CustomFoodDetails, error) {
	food, err := form.customFood(request.FoodID)
	if err != nil {
		return nil, CustomFoodDetails{}, fmt.Errorf("FatSecret client: read fields of FatSecret private food %d: %w", request.FoodID, err)
	}

	fields := form.defaults()
	if request.Name != nil {
		food.Name = *request.Name
		fields.Set("title", food.Name)
	}
	if request.Serving != nil {
		food.Serving = *request.Serving
		fields.Set("servingSize", food.Serving)
	}
	if request.Calories != nil {
		food.Calories = *request.Calories
		fields.Set("energyPerPortion", strconv.FormatFloat(food.Calories, 'f', -1, 64))
	}
	if request.Protein != nil {
		food.Protein = *request.Protein
		fields.Set("proteinPerPortion", strconv.FormatFloat(food.Protein, 'f', -1, 64))
	}
	if request.Fat != nil {
		food.Fat = *request.Fat
		fields.Set("fatPerPortion", strconv.FormatFloat(food.Fat, 'f', -1, 64))
	}
	if request.Carbs != nil {
		food.Carbs = *request.Carbs
		fields.Set("carbohydratePerPortion", strconv.FormatFloat(food.Carbs, 'f', -1, 64))
	}
	if request.Grams != nil {
		food.Grams = request.Grams
		fields.Set("servingAmount", strconv.FormatFloat(*request.Grams, 'f', -1, 64))
		fields.Set("servingAmountUnit", "g")
	}
	fields.Set("action", "Save")

	return fields, food, nil
}

func parseAmount(value string) (float64, error) {
	value = strings.ReplaceAll(strings.TrimSpace(value), ",", "")
	parts := strings.Fields(value)
	if len(parts) == 1 || len(parts) == 2 {
		if numerator, denominator, ok := strings.Cut(parts[len(parts)-1], "/"); ok {
			top, errTop := strconv.ParseFloat(numerator, 64)
			bottom, errBottom := strconv.ParseFloat(denominator, 64)
			whole := 0.0
			var errWhole error
			if len(parts) == 2 {
				whole, errWhole = strconv.ParseFloat(parts[0], 64)
			}
			if errTop != nil || errBottom != nil || errWhole != nil || bottom == 0 {
				return 0, errUnexpectedPage
			}

			amount := whole + top/bottom
			if math.IsNaN(amount) || math.IsInf(amount, 0) {
				return 0, errUnexpectedPage
			}

			return amount, nil
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("FatSecret client: parse amount from FatSecret form: %w", err)
	}

	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0, errUnexpectedPage
	}

	return amount, nil
}
