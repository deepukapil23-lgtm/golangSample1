package main

// JobApplyAgent is an interactive CLI that:
//  1. Fetches live job postings from RemoteOK, LinkedIn, Indeed, and WellFound.
//  2. Displays each job's actual location.
//  3. Lets you select one or more jobs by number.
//  4. Collects your profile (name, email, years of Go experience, LinkedIn).
//  5. Generates a tailored cover-letter text file for each selected job.
//  6. Saves an application package under ~/job-applications/<slug>/.
//  7. Opens the job's apply URL in your default browser.
//
// Usage:
//
//	go run main.go                                              # all sources, "golang" keyword
//	go run main.go -limit 10                                    # top 10 jobs per source
//	go run main.go -keyword "backend engineer"                  # custom keyword
//	go run main.go -location "remote"                           # remote jobs only
//	go run main.go -location "New York"                         # jobs in New York
//	go run main.go -keyword "golang" -location "USA"            # golang jobs in USA
//	go run main.go -source remoteok,linkedin                    # specific sources only
//	go run main.go -source linkedin -keyword "rust" -location "remote"

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
)

// ── source name constants ─────────────────────────────────────────────────────

const (
	srcRemoteOK  = "RemoteOK"
	srcLinkedIn  = "LinkedIn"
	srcIndeed    = "Indeed"
	srcWellFound = "WellFound"
)

// ── data types ────────────────────────────────────────────────────────────────

type job struct {
	Company   string
	Position  string
	Tags      []string
	Location  string
	Date      string
	URL       string
	ApplyURL  string
	SalaryMin json.Number
	SalaryMax json.Number
	Source    string // RemoteOK | LinkedIn | Indeed | WellFound
}

type applicantProfile struct {
	FullName  string
	Email     string
	GoYears   string
	LinkedIn  string
	ApplyDate string
}

// ── entry point ───────────────────────────────────────────────────────────────

func main() {
	limit    := flag.Int("limit", 15, "max jobs to fetch and display per source")
	keyword  := flag.String("keyword", "golang", "search keyword")
	source   := flag.String("source", "all", "comma-separated sources: remoteok,linkedin,indeed,wellfound (or 'all')")
	location := flag.String("location", "", "case-insensitive location filter (e.g. \"remote\", \"USA\", \"New York\")")
	flag.Parse()

	sources := parseSources(*source)
	fmt.Printf("Searching \"%s\" jobs across: %s", *keyword, strings.Join(sources, ", "))
	if *location != "" {
		fmt.Printf("  [location filter: %s]", *location)
	}
	fmt.Println()

	var (
		mu      sync.Mutex
		allJobs []job
		wg      sync.WaitGroup
	)

	for _, src := range sources {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			var jobs []job
			switch s {
			case srcRemoteOK:
				jobs = fetchRemoteOK(*keyword, *limit)
			case srcLinkedIn:
				jobs = fetchLinkedIn(*keyword, *limit)
			case srcIndeed:
				jobs = fetchIndeed(*keyword, *limit)
			case srcWellFound:
				jobs = fetchWellFound(*keyword, *limit)
			}
			mu.Lock()
			allJobs = append(allJobs, jobs...)
			mu.Unlock()
		}(src)
	}
	wg.Wait()

	// Apply optional location filter.
	if *location != "" {
		loc := strings.ToLower(*location)
		var filtered []job
		for _, j := range allJobs {
			if strings.Contains(strings.ToLower(j.Location), loc) {
				filtered = append(filtered, j)
			}
		}
		allJobs = filtered
	}

	if len(allJobs) == 0 {
		fmt.Println("No matching jobs found.")
		return
	}

	// Sort by source then position for a deterministic display.
	sort.Slice(allJobs, func(i, j int) bool {
		if allJobs[i].Source != allJobs[j].Source {
			return allJobs[i].Source < allJobs[j].Source
		}
		return allJobs[i].Position < allJobs[j].Position
	})

	printJobList(allJobs)

	selected := promptSelection(len(allJobs))
	if len(selected) == 0 {
		fmt.Println("No jobs selected. Exiting.")
		return
	}

	profile := collectProfile()

	for _, idx := range selected {
		j := allJobs[idx]
		fmt.Printf("\n▶  Processing: %s @ %s [%s]\n", j.Position, j.Company, j.Source)
		dir := saveApplication(j, profile)
		fmt.Printf("   ✓ Application saved  → %s\n", dir)
		openBrowser(applyURL(j))
		fmt.Printf("   ✓ Opened apply URL  → %s\n", applyURL(j))
	}

	fmt.Printf("\nDone. Applied to %d job(s). Good luck!\n", len(selected))
}

// parseSources parses the -source flag into canonical source name(s).
func parseSources(s string) []string {
	all := []string{srcRemoteOK, srcLinkedIn, srcIndeed, srcWellFound}
	if strings.EqualFold(strings.TrimSpace(s), "all") {
		return all
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(s, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "remoteok":
			if !seen[srcRemoteOK] {
				out = append(out, srcRemoteOK)
				seen[srcRemoteOK] = true
			}
		case "linkedin":
			if !seen[srcLinkedIn] {
				out = append(out, srcLinkedIn)
				seen[srcLinkedIn] = true
			}
		case "indeed":
			if !seen[srcIndeed] {
				out = append(out, srcIndeed)
				seen[srcIndeed] = true
			}
		case "wellfound":
			if !seen[srcWellFound] {
				out = append(out, srcWellFound)
				seen[srcWellFound] = true
			}
		}
	}
	return out
}

// ── fetchers ──────────────────────────────────────────────────────────────────

// fetchRemoteOK uses RemoteOK's public JSON API.
func fetchRemoteOK(keyword string, limit int) []job {
	tag := "golang"
	if keyword != "" {
		tag = url.QueryEscape(strings.ToLower(keyword))
	}
	apiURL := "https://remoteok.com/api?tag=" + tag

	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remoteok: %v\n", err)
		return nil
	}
	req.Header.Set("User-Agent", "golang-job-apply-agent/1.0")
	req.Header.Set("Accept", "application/json")

	fmt.Println("  → RemoteOK ...")
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remoteok: %v\n", err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "remoteok: HTTP %s\n", resp.Status)
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		fmt.Fprintf(os.Stderr, "remoteok: parse JSON: %v\n", err)
		return nil
	}

	var jobs []job
	for i, r := range raw {
		if i == 0 {
			continue // first element is a legal notice, not a job
		}
		var rj struct {
			Company   string      `json:"company"`
			Position  string      `json:"position"`
			Tags      []string    `json:"tags"`
			Location  string      `json:"location"`
			Date      string      `json:"date"`
			URL       string      `json:"url"`
			ApplyURL  string      `json:"apply_url"`
			SalaryMin json.Number `json:"salary_min"`
			SalaryMax json.Number `json:"salary_max"`
		}
		if err := json.Unmarshal(r, &rj); err == nil && rj.Position != "" {
			jobs = append(jobs, job{
				Company:   rj.Company,
				Position:  rj.Position,
				Tags:      rj.Tags,
				Location:  rj.Location,
				Date:      rj.Date,
				URL:       rj.URL,
				ApplyURL:  rj.ApplyURL,
				SalaryMin: rj.SalaryMin,
				SalaryMax: rj.SalaryMax,
				Source:    srcRemoteOK,
			})
			if len(jobs) >= limit {
				break
			}
		}
	}
	return jobs
}

// fetchLinkedIn uses LinkedIn's unauthenticated guest jobs search endpoint.
// Targets worldwide remote (f_WT=2) listings.
// If the response cannot be parsed, a fallback search-URL entry is returned.
func fetchLinkedIn(keyword string, limit int) []job {
	if keyword == "" {
		keyword = "golang"
	}
	searchURL := fmt.Sprintf(
		"https://www.linkedin.com/jobs-guest/jobs/api/seeMoreJobPostings/search?keywords=%s&location=Worldwide&f_WT=2&start=0",
		url.QueryEscape(keyword),
	)

	client := &http.Client{Timeout: 20 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, searchURL, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.5")

	fmt.Println("  → LinkedIn ...")
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "linkedin: %v\n", err)
		return linkedInFallback(keyword)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "linkedin: HTTP %s\n", resp.Status)
		return linkedInFallback(keyword)
	}

	body, _ := io.ReadAll(resp.Body)
	jobs := parseLinkedInHTML(string(body), limit)
	if len(jobs) == 0 {
		return linkedInFallback(keyword)
	}
	return jobs
}

func linkedInFallback(keyword string) []job {
	u := fmt.Sprintf(
		"https://www.linkedin.com/jobs/search/?keywords=%s&f_WT=2",
		url.QueryEscape(keyword),
	)
	return []job{{
		Position: fmt.Sprintf(`Search LinkedIn for "%s" (remote)`, keyword),
		Company:  "LinkedIn",
		Location: "Remote / Worldwide",
		URL:      u,
		ApplyURL: u,
		Source:   srcLinkedIn,
	}}
}

// fetchIndeed fetches Indeed remote jobs and extracts JSON-LD structured data.
func fetchIndeed(keyword string, limit int) []job {
	if keyword == "" {
		keyword = "golang"
	}
	searchURL := fmt.Sprintf(
		"https://www.indeed.com/jobs?q=%s&l=remote&sort=date&limit=%d",
		url.QueryEscape(keyword),
		limit,
	)

	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			return nil
		},
	}
	req, _ := http.NewRequest(http.MethodGet, searchURL, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	fmt.Println("  → Indeed ...")
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "indeed: %v\n", err)
		return indeedFallback(keyword, searchURL)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	jobs := parseJSONLDJobs(string(body), srcIndeed, limit)
	if len(jobs) == 0 {
		fmt.Fprintf(os.Stderr, "indeed: no structured data found (site may require browser verification)\n")
		return indeedFallback(keyword, searchURL)
	}
	return jobs
}

func indeedFallback(keyword, searchURL string) []job {
	return []job{{
		Position: fmt.Sprintf(`Search Indeed for "%s" (remote)`, keyword),
		Company:  "Indeed",
		Location: "Remote / Worldwide",
		URL:      searchURL,
		ApplyURL: searchURL,
		Source:   srcIndeed,
	}}
}

// fetchWellFound fetches WellFound (formerly AngelList Talent) startup jobs.
// WellFound is a React SPA; structured data is extracted when available,
// otherwise a search-URL fallback entry is returned.
func fetchWellFound(keyword string, limit int) []job {
	if keyword == "" {
		keyword = "golang"
	}
	searchURL := fmt.Sprintf(
		"https://wellfound.com/jobs?q=%s&remote=true",
		url.QueryEscape(keyword),
	)

	client := &http.Client{Timeout: 20 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, searchURL, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "en-US,en;q=0.5")

	fmt.Println("  → WellFound ...")
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wellfound: %v\n", err)
		return wellFoundFallback(keyword, searchURL)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	jobs := parseJSONLDJobs(string(body), srcWellFound, limit)
	if len(jobs) == 0 {
		fmt.Fprintf(os.Stderr, "wellfound: no structured data found (SPA — open browser to browse listings)\n")
		return wellFoundFallback(keyword, searchURL)
	}
	return jobs
}

func wellFoundFallback(keyword, searchURL string) []job {
	return []job{{
		Position: fmt.Sprintf(`Search WellFound for "%s" (remote)`, keyword),
		Company:  "WellFound",
		Location: "Remote / Worldwide",
		URL:      searchURL,
		ApplyURL: searchURL,
		Source:   srcWellFound,
	}}
}

// ── HTML / structured-data parsers ────────────────────────────────────────────

// LinkedIn guest endpoint HTML regexps.
var (
	reLITitle    = regexp.MustCompile(`(?s)<h3[^>]*base-search-card__title[^>]*>\s*(.*?)\s*</h3>`)
	reLICompany  = regexp.MustCompile(`(?s)<h4[^>]*base-search-card__subtitle[^>]*>\s*(.*?)\s*</h4>`)
	reLILocation = regexp.MustCompile(`(?s)<span[^>]*job-search-card__location[^>]*>\s*(.*?)\s*</span>`)
	reLIURL      = regexp.MustCompile(`href="(https://www\.linkedin\.com/jobs/view/[^"?]+)`)
	reLIDate     = regexp.MustCompile(`<time[^>]*datetime="([^"]+)"`)
	reHTMLTag    = regexp.MustCompile(`<[^>]+>`)
)

// parseLinkedInHTML extracts job listings from LinkedIn's guest HTML response.
func parseLinkedInHTML(html string, limit int) []job {
	titles := reLITitle.FindAllStringSubmatch(html, limit)
	companies := reLICompany.FindAllStringSubmatch(html, limit)
	locations := reLILocation.FindAllStringSubmatch(html, limit)
	urls := reLIURL.FindAllStringSubmatch(html, limit)
	dates := reLIDate.FindAllStringSubmatch(html, limit)

	if len(titles) == 0 {
		return nil
	}

	var jobs []job
	for i := range titles {
		position := stripHTML(titles[i][1])
		if position == "" {
			continue
		}
		company, loc, jobURL, date := "", "", "", ""
		if i < len(companies) {
			company = stripHTML(companies[i][1])
		}
		if i < len(locations) {
			loc = stripHTML(locations[i][1])
		}
		if i < len(urls) {
			jobURL = urls[i][1]
		}
		if i < len(dates) {
			date = dates[i][1]
		}
		jobs = append(jobs, job{
			Position: position,
			Company:  company,
			Location: loc,
			URL:      jobURL,
			ApplyURL: jobURL,
			Date:     date,
			Source:   srcLinkedIn,
		})
	}
	return jobs
}

// reJSONLD matches <script type="application/ld+json"> blocks.
var reJSONLD = regexp.MustCompile(`(?s)<script[^>]*type="application/ld\+json"[^>]*>(.*?)</script>`)

// parseJSONLDJobs extracts JobPosting entries from JSON-LD structured data
// embedded in an HTML page. Used for Indeed and WellFound.
func parseJSONLDJobs(html, source string, limit int) []job {
	matches := reJSONLD.FindAllStringSubmatch(html, -1)
	var jobs []job
	for _, m := range matches {
		data := strings.TrimSpace(m[1])

		// Try single object.
		var obj map[string]interface{}
		if err := json.Unmarshal([]byte(data), &obj); err == nil {
			if j, ok := jsonLDToJob(obj, source); ok {
				jobs = append(jobs, j)
				if len(jobs) >= limit {
					return jobs
				}
			}
		}

		// Try array of objects.
		var arr []map[string]interface{}
		if err := json.Unmarshal([]byte(data), &arr); err == nil {
			for _, o := range arr {
				if j, ok := jsonLDToJob(o, source); ok {
					jobs = append(jobs, j)
					if len(jobs) >= limit {
						return jobs
					}
				}
			}
		}
	}
	return jobs
}

// jsonLDToJob converts a JSON-LD JobPosting object to a job.
func jsonLDToJob(obj map[string]interface{}, source string) (job, bool) {
	typ, _ := obj["@type"].(string)
	if !strings.EqualFold(typ, "JobPosting") {
		return job{}, false
	}
	title, _ := obj["title"].(string)
	if title == "" {
		return job{}, false
	}

	company := ""
	if org, ok := obj["hiringOrganization"].(map[string]interface{}); ok {
		company, _ = org["name"].(string)
	}

	loc := ""
	if jl, ok := obj["jobLocation"].(map[string]interface{}); ok {
		if addr, ok := jl["address"].(map[string]interface{}); ok {
			city, _ := addr["addressLocality"].(string)
			region, _ := addr["addressRegion"].(string)
			loc = city
			if region != "" && city != "" {
				loc += ", " + region
			} else if region != "" {
				loc = region
			}
		}
	}
	if loc == "" {
		if wt, _ := obj["jobLocationType"].(string); wt == "TELECOMMUTE" {
			loc = "Remote"
		}
	}

	date, _ := obj["datePosted"].(string)
	jobURL, _ := obj["url"].(string)
	if jobURL == "" {
		jobURL, _ = obj["@id"].(string)
	}

	return job{
		Position: strings.TrimSpace(title),
		Company:  strings.TrimSpace(company),
		Location: strings.TrimSpace(loc),
		Date:     date,
		URL:      jobURL,
		ApplyURL: jobURL,
		Source:   source,
	}, true
}

func stripHTML(s string) string {
	return strings.TrimSpace(reHTMLTag.ReplaceAllString(s, ""))
}

// ── display ───────────────────────────────────────────────────────────────────

func printJobList(jobs []job) {
	sep := strings.Repeat("─", 72)
	fmt.Printf("\n%s\n", sep)
	fmt.Printf("  %d Remote Jobs Found\n", len(jobs))
	fmt.Printf("%s\n\n", sep)

	currentSrc := ""
	for i, j := range jobs {
		if j.Source != currentSrc {
			currentSrc = j.Source
			fmt.Printf("\n  ── %s ─────────────────────────────────────\n", currentSrc)
		}
		fmt.Printf("  [%2d] %-42s  %s\n", i+1, truncate(j.Position, 42), j.Company)
		if j.Location != "" {
			fmt.Printf("       Location : %s\n", j.Location)
		}
		if s := salaryRange(j.SalaryMin, j.SalaryMax); s != "" {
			fmt.Printf("       Salary   : %s\n", s)
		}
		fmt.Printf("       Posted   : %s\n", formatDate(j.Date))
	}
	fmt.Println()
}

// ── selection prompt ──────────────────────────────────────────────────────────

func promptSelection(max int) []int {
	reader := bufio.NewReader(os.Stdin)
	fmt.Println("Enter job number(s) to apply — comma-separated (e.g. 1,3,5) or 'all':")
	fmt.Print("> ")
	line, _ := reader.ReadString('\n')
	line = strings.TrimSpace(line)

	if strings.EqualFold(line, "all") {
		idx := make([]int, max)
		for i := range idx {
			idx[i] = i
		}
		return idx
	}

	seen := map[int]bool{}
	var result []int
	for _, part := range strings.Split(line, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > max {
			fmt.Printf("  Skipping invalid selection: %q\n", strings.TrimSpace(part))
			continue
		}
		if !seen[n] {
			seen[n] = true
			result = append(result, n-1) // convert to 0-based
		}
	}
	return result
}

// ── profile collection ────────────────────────────────────────────────────────

func collectProfile() applicantProfile {
	r := bufio.NewReader(os.Stdin)

	fmt.Println("\n── Your Profile ────────────────────────────────────────────")
	name := prompt(r, "Full name")
	email := prompt(r, "Email address")
	years := prompt(r, "Years of Go experience")
	linkedin := prompt(r, "LinkedIn URL (press Enter to skip)")

	return applicantProfile{
		FullName:  name,
		Email:     email,
		GoYears:   years,
		LinkedIn:  linkedin,
		ApplyDate: time.Now().Format("January 2, 2006"),
	}
}

func prompt(r *bufio.Reader, label string) string {
	fmt.Printf("  %s: ", label)
	line, _ := r.ReadString('\n')
	return strings.TrimSpace(line)
}

// ── application saving ────────────────────────────────────────────────────────

const coverLetterTmpl = `{{.ApplyDate}}

Hiring Team
{{.Company}}

Dear Hiring Manager,

I am writing to express my strong interest in the {{.Position}} role at {{.Company}}.
With {{.GoYears}} years of hands-on experience writing production Go, I have built
and maintained high-performance services, RESTful APIs, and distributed systems.
{{if .Location}}The {{.Location}} location is a great fit for me.{{end}}

What draws me particularly to {{.Company}} is the opportunity to work on the
challenges described in your {{.Position}} posting. I enjoy working in fast-moving
environments where Go's concurrency model, simplicity, and performance
characteristics are leveraged to solve real engineering problems.

I am confident that my background aligns well with your requirements, and I would
welcome the opportunity to discuss how I can contribute to your team.

{{if .LinkedIn}}LinkedIn: {{.LinkedIn}}
{{end}}Best regards,
{{.FullName}}
{{.Email}}
`

type letterData struct {
	applicantProfile
	Position string
	Company  string
	Location string
}

func saveApplication(j job, p applicantProfile) string {
	slug := sanitize(fmt.Sprintf("%s-%s-%s", j.Company, j.Position, time.Now().Format("2006-01-02")))
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "job-applications", slug)

	if err := os.MkdirAll(dir, 0o750); err != nil {
		fatalf("create dir %s: %v", dir, err)
	}

	// cover letter
	tmpl := template.Must(template.New("cl").Parse(coverLetterTmpl))
	clPath := filepath.Join(dir, "cover_letter.txt")
	f, err := os.Create(clPath)
	if err != nil {
		fatalf("create cover letter: %v", err)
	}
	_ = tmpl.Execute(f, letterData{
		applicantProfile: p,
		Position:         j.Position,
		Company:          j.Company,
		Location:         location(j),
	})
	f.Close()

	// job details snapshot
	details := map[string]any{
		"position":   j.Position,
		"company":    j.Company,
		"location":   location(j),
		"tags":       j.Tags,
		"date":       j.Date,
		"apply_url":  applyURL(j),
		"salary":     salaryRange(j.SalaryMin, j.SalaryMax),
		"source":     j.Source,
		"applied_at": time.Now().Format(time.RFC3339),
	}
	detPath := filepath.Join(dir, "job_details.json")
	df, err := os.Create(detPath)
	if err != nil {
		fatalf("create job details: %v", err)
	}
	enc := json.NewEncoder(df)
	enc.SetIndent("", "  ")
	_ = enc.Encode(details)
	df.Close()

	return dir
}

// ── browser opener ────────────────────────────────────────────────────────────

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	default:
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	}
	_ = cmd.Start() // best-effort; ignore error if no display
}

// ── helpers ───────────────────────────────────────────────────────────────────

func applyURL(j job) string {
	if j.ApplyURL != "" {
		return j.ApplyURL
	}
	return j.URL
}

func location(j job) string {
	if j.Location == "" || strings.EqualFold(j.Location, "worldwide") {
		return "Worldwide / Remote"
	}
	return j.Location
}

func salaryRange(min, max json.Number) string {
	lo := min.String()
	hi := max.String()
	if lo == "" || lo == "0" {
		return ""
	}
	if hi == "" || hi == "0" || hi == lo {
		return "$" + lo + "/yr  "
	}
	return "$" + lo + " – $" + hi + "/yr  "
}

func formatDate(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	if s == "" {
		return "N/A"
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// sanitize replaces characters that are unsafe in directory names.
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case r == ' ' || r == '_':
			b.WriteByte('-')
		}
	}
	return b.String()
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
