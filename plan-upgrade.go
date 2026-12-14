package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

const (
	rancherMatrixBase  = "https://www.suse.com/suse-rancher/support-matrix/all-supported-versions"
	harvesterMatrixURL = "https://www.suse.com/suse-harvester/support-matrix/all-supported-versions/"
)

// ---------------------------------------------------------------------------
// Output Structs
// ---------------------------------------------------------------------------

type UpgradeStep struct {
	Step                int      `json:"step"`
	Schedule            string   `json:"schedule"`
	Action              string   `json:"action"`
	PreChecksAndBackups []string `json:"pre_checks_and_backups"`
	TestingWindow       string   `json:"testing_window"`
}

type PlanSummary struct {
	CurrentRancher         string `json:"current_rancher"`
	TargetRancher          string `json:"target_rancher"`
	RancherHopPath         string `json:"rancher_hop_path"`
	StartingLocalK8s       string `json:"starting_local_k8s"`
	EndingLocalK8s         string `json:"ending_local_k8s"`
	StartingDownstreamK8s  string `json:"starting_downstream_k8s"`
	EndingDownstreamK8s    string `json:"ending_downstream_k8s"`
	TargetRancherK8sRange  string `json:"target_rancher_k8s_range"`
	FirstMaintenanceWindow string `json:"first_maintenance_window"`
	FinalMaintenanceWindow string `json:"final_maintenance_window"`
	WeekendsOnly           bool   `json:"weekends_only"`
	TestingWindowHours     int    `json:"testing_window_hours"`
	StartingBackupOperator string `json:"starting_backup_operator"`
	TargetBackupOperator   string `json:"target_backup_operator"`
	TargetLonghornVersions string `json:"target_longhorn_versions"`
	OSCheck                string `json:"os_check"`
	PreUpgradeWarnings		 []string `json:"pre_upgrade_warnings"`
	RancherSupportMatrix   string `json:"rancher_support_matrix"`
	HarvesterSupportMatrix string `json:"harvester_support_matrix"`
}

type UpgradePlan struct {
	Summary PlanSummary   `json:"summary"`
	Steps   []UpgradeStep `json:"steps"`
}

// ---------------------------------------------------------------------------
// Internal Hop Matrix Data
// ---------------------------------------------------------------------------

type HopData struct {
	RequestedVersion string
	Version          string
	SourceURL        string
	Err              error
	K8sLowest        string
	K8sHighest       string
	BackupOp         string
	Longhorn         string
	OS               map[string][]string
}

type semverInfo struct {
	maj, min, pat int
	raw           string
}

// ---------------------------------------------------------------------------
// Precompiled Regexes
// ---------------------------------------------------------------------------

var (
	windowRe    = regexp.MustCompile(`^(\d+)([hdw]?)$`)
	digitsRe    = regexp.MustCompile(`\d+`)
	rancherSlug = regexp.MustCompile(`(?i)/rancher-v(\d+)-(\d+)-(\d+)/?(?:["?#]|$)`)
	semverRe    = regexp.MustCompile(`v\d+\.\d+\.\d+`)
	k8sMinorRe  = regexp.MustCompile(`v\d+\.\d+`)
	verNumRe    = regexp.MustCompile(`v?\d+\.\d+`)
	majMinRe    = regexp.MustCompile(`v?(\d+)\.(\d+)`)
	spaceRe     = regexp.MustCompile(`\s+`)
	k8sSecRe    = regexp.MustCompile(`(?i)Supported Kubernetes|Kubernetes Platforms`)
	k8sExclRe   = regexp.MustCompile(`(?i)OS|Operating System|Provisioned Through Rancher|Windows`)
	osSecRe     = regexp.MustCompile(`(?i)RKE2 Provisioned Through Rancher|K3s Provisioned Through Rancher|Provisioned Through Rancher`)
	longhornRe  = regexp.MustCompile(`(?i)Longhorn|SUSE Storage`)
	appsSecRe   = regexp.MustCompile(`(?i)Rancher Apps|Apps & Marketplace|\bApps\b`)
)

// ---------------------------------------------------------------------------
// Shared Pooled HTTP Client
// ---------------------------------------------------------------------------

func newHTTPClient() *http.Client {
	transport := &http.Transport{
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     30 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   25 * time.Second,
	}
}

func fetchHTMLDoc(client *http.Client, url string) (*html.Node, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}
	return html.Parse(resp.Body)
}

// ---------------------------------------------------------------------------
// Version Discovery (bypasses stale Cloudflare redirects)
// ---------------------------------------------------------------------------

func discoverRancherVersions(client *http.Client) (latestOverall string, latestByMinor map[string]string, err error) {
	indexURL := rancherMatrixBase + "/"
	doc, err := fetchHTMLDoc(client, indexURL)
	if err != nil {
		return "", nil, err
	}

	bestByMinor := make(map[string]semverInfo)
	var overallBest *semverInfo

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "a") {
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "href") {
					if m := rancherSlug.FindStringSubmatch(a.Val); m != nil {
						maj, _ := strconv.Atoi(m[1])
						min, _ := strconv.Atoi(m[2])
						pat, _ := strconv.Atoi(m[3])
						minorKey := fmt.Sprintf("%d.%d", maj, min)
						cand := semverInfo{
							maj: maj, min: min, pat: pat,
							raw: fmt.Sprintf("%d.%d.%d", maj, min, pat),
						}
						if cur, ok := bestByMinor[minorKey]; !ok || cand.pat > cur.pat {
							bestByMinor[minorKey] = cand
						}
						if overallBest == nil ||
							cand.maj > overallBest.maj ||
							(cand.maj == overallBest.maj && cand.min > overallBest.min) ||
							(cand.maj == overallBest.maj && cand.min == overallBest.min && cand.pat > overallBest.pat) {
							best := cand
							overallBest = &best
						}
					}
					break
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	if overallBest == nil {
		return "", nil, fmt.Errorf("no published Rancher versions found on %s", indexURL)
	}

	latestByMinor = make(map[string]string, len(bestByMinor))
	for k, v := range bestByMinor {
		latestByMinor[k] = v.raw
	}
	return overallBest.raw, latestByMinor, nil
}

// ---------------------------------------------------------------------------
// Fast Targeted HTML Table Extractor
// ---------------------------------------------------------------------------

type rawCell struct {
	text    string
	rowspan int
	colspan int
}

func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

func extractNodeText(n *html.Node, buf *strings.Builder) {
	if n.Type == html.ElementNode {
		switch strings.ToLower(n.Data) {
		case "sup", "script", "style":
			return
		case "br", "li", "p":
			buf.WriteByte(' ')
		}
	}
	if n.Type == html.TextNode {
		buf.WriteString(n.Data)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		extractNodeText(c, buf)
	}
}

func nodeText(n *html.Node) string {
	var buf strings.Builder
	extractNodeText(n, &buf)
	return cleanText(buf.String())
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func parseTableRows(tableNode *html.Node) []map[string]string {
	var rawRows [][]rawCell

	var findTR func(*html.Node)
	findTR = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "table" && n != tableNode {
				return
			}
			if tag == "tr" {
				var row []rawCell
				var findCells func(*html.Node)
				findCells = func(cn *html.Node) {
					if cn.Type == html.ElementNode {
						ctag := strings.ToLower(cn.Data)
						if ctag == "th" || ctag == "td" {
							rs, _ := strconv.Atoi(getAttr(cn, "rowspan"))
							if rs < 1 {
								rs = 1
							}
							cs, _ := strconv.Atoi(getAttr(cn, "colspan"))
							if cs < 1 {
								cs = 1
							}
							row = append(row, rawCell{
								text:    nodeText(cn),
								rowspan: rs,
								colspan: cs,
							})
							return
						}
					}
					for cc := cn.FirstChild; cc != nil; cc = cc.NextSibling {
						findCells(cc)
					}
				}
				findCells(n)

				for _, c := range row {
					if c.text != "" {
						rawRows = append(rawRows, row)
						break
					}
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			findTR(c)
		}
	}
	findTR(tableNode)

	type coord struct{ r, c int }
	spans := make(map[coord]string)
	var grid [][]string

	for rIdx, row := range rawRows {
		var outRow []string
		cIdx := 0
		for _, cell := range row {
			for {
				if val, ok := spans[coord{rIdx, cIdx}]; ok {
					outRow = append(outRow, val)
					delete(spans, coord{rIdx, cIdx})
					cIdx++
				} else {
					break
				}
			}
			for dc := 0; dc < cell.colspan; dc++ {
				outRow = append(outRow, cell.text)
				for dr := 1; dr < cell.rowspan; dr++ {
					spans[coord{rIdx + dr, cIdx + dc}] = cell.text
				}
			}
			cIdx += cell.colspan
		}
		for {
			if val, ok := spans[coord{rIdx, cIdx}]; ok {
				outRow = append(outRow, val)
				delete(spans, coord{rIdx, cIdx})
				cIdx++
			} else {
				break
			}
		}
		grid = append(grid, outRow)
	}

	if len(grid) < 2 {
		return nil
	}

	headers := make([]string, len(grid[0]))
	seen := make(map[string]int)
	for i, h := range grid[0] {
		key := h
		if key == "" {
			key = fmt.Sprintf("column_%d", i+1)
		}
		seen[key]++
		if seen[key] > 1 {
			key = fmt.Sprintf("%s_%d", key, seen[key])
		}
		headers[i] = key
	}

	rows := make([]map[string]string, 0, len(grid)-1)
	for _, r := range grid[1:] {
		rowMap := make(map[string]string, len(headers))
		for i, h := range headers {
			if i < len(r) {
				rowMap[h] = r[i]
			}
		}
		rows = append(rows, rowMap)
	}
	return rows
}

func normalizeBackupOp(raw string) string {
	s := strings.TrimSpace(raw)
	if m := majMinRe.FindStringSubmatch(s); m != nil {
		return fmt.Sprintf("%s.%s.x", m[1], m[2])
	}
	return s
}

func fetchHopData(client *http.Client, verStr string, needOS bool) HopData {
	cleanVer := strings.TrimPrefix(strings.TrimSpace(verStr), "v")
	slug := "rancher-v" + strings.ReplaceAll(cleanVer, ".", "-")
	url := fmt.Sprintf("%s/%s/", rancherMatrixBase, slug)

	hop := HopData{
		RequestedVersion: verStr,
		Version:          "v" + cleanVer,
		SourceURL:        url,
		BackupOp:         "matching Rancher minor release",
		Longhorn:         "Refer to the official SUSE Rancher Support Matrix",
	}

	doc, err := fetchHTMLDoc(client, url)
	if err != nil {
		hop.Err = err
		return hop
	}

	var pageTitle string
	currentHeading := ""
	var lhVersions []string
	lhSeen := make(map[string]bool)

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			switch tag {
			case "h1", "h2", "h3", "h4":
				txt := nodeText(n)
				if txt != "" {
					if tag == "h1" && pageTitle == "" {
						pageTitle = txt
					}
					currentHeading = txt
				}
				return
			case "table":
				isK8s := k8sSecRe.MatchString(currentHeading) && !k8sExclRe.MatchString(currentHeading)
				isOS := needOS && hop.OS == nil && osSecRe.MatchString(currentHeading)
				isLH := longhornRe.MatchString(currentHeading)
				isApps := appsSecRe.MatchString(currentHeading)

				if !isK8s && !isOS && !isLH && !isApps {
					return
				}

				rows := parseTableRows(n)
				if len(rows) == 0 {
					return
				}

				if isK8s && hop.K8sLowest == "" {
					for _, row := range rows {
						var low, high string
						for k, v := range row {
							kl := strings.ToLower(k)
							if strings.Contains(kl, "lowest") {
								low = k8sMinorRe.FindString(v)
							} else if strings.Contains(kl, "highest") {
								high = k8sMinorRe.FindString(v)
							}
						}
						if low != "" && high != "" {
							hop.K8sLowest = low
							hop.K8sHighest = high
							break
						}
					}
				}

				if isOS {
					osMap := make(map[string][]string)
					for _, row := range rows {
						var osName, osVer string
						for k, v := range row {
							kl := strings.ToLower(strings.TrimSpace(k))
							switch kl {
							case "os", "operating system", "os family":
								osName = strings.TrimSpace(v)
							case "os version", "version", "versions", "verified versions":
								osVer = strings.TrimSpace(v)
							}
						}
						if osName == "" || strings.EqualFold(osName, "os") || strings.EqualFold(osName, "operating system") {
							continue
						}
						if _, ok := osMap[osName]; !ok {
							osMap[osName] = []string{}
						}
						if osVer != "" {
							exists := false
							for _, existing := range osMap[osName] {
								if existing == osVer {
									exists = true
									break
								}
							}
							if !exists {
								osMap[osName] = append(osMap[osName], osVer)
							}
						}
					}
					if len(osMap) > 0 {
						hop.OS = osMap
					}
				}

				if isLH {
					for _, row := range rows {
						keys := make([]string, 0, len(row))
						for k := range row {
							keys = append(keys, k)
						}
						sort.Strings(keys)
						for _, k := range keys {
							if strings.Contains(strings.ToLower(k), "rancher") {
								continue
							}
							val := strings.TrimSpace(row[k])
							if verNumRe.MatchString(val) && !lhSeen[val] {
								lhSeen[val] = true
								lhVersions = append(lhVersions, val)
							}
						}
					}
				}

				if isApps && hop.BackupOp == "matching Rancher minor release" {
					for _, row := range rows {
						hasBackup := false
						for k, v := range row {
							if strings.Contains(strings.ToLower(k+" "+v), "backup") {
								hasBackup = true
								break
							}
						}
						if !hasBackup {
							continue
						}
						keys := make([]string, 0, len(row))
						for k := range row {
							keys = append(keys, k)
						}
						sort.Strings(keys)
						for _, k := range keys {
							val := strings.TrimSpace(row[k])
							if verNumRe.MatchString(val) {
								hop.BackupOp = normalizeBackupOp(val)
								break
							}
						}
						if hop.BackupOp != "matching Rancher minor release" {
							break
						}
					}
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	if match := semverRe.FindString(pageTitle); match != "" {
		hop.Version = match
	}
	if len(lhVersions) > 0 {
		hop.Longhorn = strings.Join(lhVersions, ", ")
	}
	return hop
}

// ---------------------------------------------------------------------------
// Parsing & Validation Helpers
// ---------------------------------------------------------------------------

func parseWindowHours(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	m := windowRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid testing window %q: use formats like 24h, 48h, 3d, or 1w", raw)
	}
	val, _ := strconv.Atoi(m[1])
	unit := m[2]
	if unit == "" {
		unit = "h"
	}
	mult := map[string]int{"h": 1, "d": 24, "w": 168}[unit]
	hours := val * mult
	if hours < 24 || hours > 168 {
		return 0, fmt.Errorf("testing window must be between 24h and 168h (1w); got %dh", hours)
	}
	return hours, nil
}

func parseSemver(raw string) (maj, min, pat int) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	nums := digitsRe.FindAllString(cleaned, 3)
	if len(nums) > 0 {
		maj, _ = strconv.Atoi(nums[0])
	}
	if len(nums) > 1 {
		min, _ = strconv.Atoi(nums[1])
	}
	if len(nums) > 2 {
		pat, _ = strconv.Atoi(nums[2])
	}
	return
}

func parseK8sMinor(raw string) (maj, min int, err error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	nums := digitsRe.FindAllString(cleaned, 2)
	if len(nums) < 2 {
		return 0, 0, fmt.Errorf("invalid Kubernetes version %q", raw)
	}
	maj, _ = strconv.Atoi(nums[0])
	min, _ = strconv.Atoi(nums[1])
	return maj, min, nil
}

func parseMaintStart(raw string) (time.Time, error) {
	layouts := []string{
		"2006-01-02 15:04",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(raw), time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid maintenance start %q: use e.g. '2026-12-05 22:00'", raw)
}

func snapToWeekend(t time.Time, hour, min int) time.Time {
	wd := t.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return t
	}
	daysUntilSat := int(time.Saturday - wd)
	if daysUntilSat < 0 {
		daysUntilSat += 7
	}
	sat := t.AddDate(0, 0, daysUntilSat)
	return time.Date(sat.Year(), sat.Month(), sat.Day(), hour, min, 0, 0, t.Location())
}

var osTokenRe = regexp.MustCompile(`[a-z0-9.]+`)
func evaluateOS(osInput string, osMap map[string][]string) string {
	trimmed := strings.TrimSpace(osInput)
	if trimmed == "" {
		return "Not provided (pass --os 'SLES 15 SP6' to check OS compatibility)"
	}
	if len(osMap) == 0 {
		return "No OS matrix returned for target Rancher version"
	}

	families := make([]string, 0, len(osMap))
	for f := range osMap {
		families = append(families, f)
	}
	sort.Strings(families)

	lowerInput := strings.ToLower(trimmed)
	inputTokens := osTokenRe.FindAllString(lowerInput, -1)

	// Extract the leading OS name/distro tokens before the version number (e.g., "rhel" from "RHEL 8.10", "sles" from "SLES 15 SP5", "sle micro" from "SLE Micro 6.1")
	var nameTokens []string
	var verTokens []string
	foundDigit := false
	for _, tok := range inputTokens {
		if !foundDigit && len(tok) > 0 && tok[0] >= '0' && tok[0] <= '9' {
			foundDigit = true
		}
		if foundDigit {
			verTokens = append(verTokens, tok)
		} else {
			nameTokens = append(nameTokens, tok)
		}
	}

	osNameQuery := strings.Join(nameTokens, " ")
	verPart := strings.Join(verTokens, " ")

	matchedFamily := ""
	for _, f := range families {
		lf := strings.ToLower(f)
		// Match either direction: user typed "RHEL" inside "RHEL Oracle Linux...", or full family name
		if (osNameQuery != "" && strings.Contains(lf, osNameQuery)) || strings.Contains(lowerInput, lf) {
			matchedFamily = f
			break
		}
	}

	if matchedFamily == "" {
		var avail []string
		for _, f := range families {
			avail = append(avail, fmt.Sprintf("%s (%s)", f, strings.Join(osMap[f], "/")))
		}
		return fmt.Sprintf("[UPGRADE_NEEDED] OS %q is not in the target matrix. Supported: %s", trimmed, strings.Join(avail, ", "))
	}

	supportedList := strings.Join(osMap[matchedFamily], ", ")
	if verPart == "" {
		return fmt.Sprintf("[CHECK_MINOR] Family %q is supported on versions: %s", matchedFamily, supportedList)
	}

	// Normalize whitespace/hyphens for flexible version matching (e.g., "15 SP7" vs "15-SP7")
	normVer := strings.NewReplacer("-", " ", "_", " ").Replace(verPart)
	for _, sv := range osMap[matchedFamily] {
		normSV := strings.NewReplacer("-", " ", "_", " ").Replace(strings.ToLower(strings.TrimSpace(sv)))
		if normSV == normVer || strings.Contains(normSV, normVer) || strings.Contains(normVer, normSV) {
			return fmt.Sprintf("[OK] %q is supported (matches %s: %s)", trimmed, matchedFamily, sv)
		}
	}

	return fmt.Sprintf("[UPGRADE_NEEDED] OS UPGRADE REQUIRED: %q is NOT supported on target Rancher. Supported %s versions: %s",
		trimmed, matchedFamily, supportedList)
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

func main() {
	var (
		curRancher          string
		targetRancher       string
		curK8s              string
		targetK8s           string
		downstreamK8s       string
		targetDownstreamK8s string
		nodeOS              string
		windowRaw           string
		maintStart          string
		weekendsOnly        bool
		jsonOut             bool
	)

	fs := flag.NewFlagSet("plan-upgrade", flag.ExitOnError)
	fs.StringVar(&curRancher, "c", "", "Current Rancher version (e.g., 2.11.5)")
	fs.StringVar(&curRancher, "current-rancher", "", "Current Rancher version (e.g., 2.11.5)")
	fs.StringVar(&targetRancher, "t", "latest", "Target Rancher version")
	fs.StringVar(&targetRancher, "target-rancher", "latest", "Target Rancher version")
	fs.StringVar(&curK8s, "k", "", "Current local/Rancher Kubernetes minor version (e.g., v1.31)")
	fs.StringVar(&curK8s, "current-k8s", "", "Current local/Rancher Kubernetes minor version (e.g., v1.31)")
	fs.StringVar(&targetK8s, "target-k8s", "", "Target local/Rancher Kubernetes minor version (default: min required by target Rancher)")
	fs.StringVar(&downstreamK8s, "d", "", "Current downstream cluster Kubernetes minor version (default: same as -k)")
	fs.StringVar(&downstreamK8s, "downstream-k8s", "", "Current downstream cluster Kubernetes minor version (default: same as -k)")
	fs.StringVar(&targetDownstreamK8s, "target-downstream-k8s", "", "Target downstream cluster Kubernetes minor version (default: same as --target-k8s)")
	fs.StringVar(&nodeOS, "os", "", "Current node OS & version (e.g., 'SLES 15 SP5' or 'RHEL 8.10')")
	fs.StringVar(&windowRaw, "w", "48h", "Testing window between steps: 24h to 168h / 1w")
	fs.StringVar(&windowRaw, "window", "48h", "Testing window between steps: 24h to 168h / 1w")
	fs.StringVar(&maintStart, "s", "", "Optional expected start of maintenance window (e.g., '2026-12-05 22:00')")
	fs.StringVar(&maintStart, "start", "", "Optional expected start of maintenance window (e.g., '2026-12-05 22:00')")
	fs.BoolVar(&weekendsOnly, "weekends", false, "Schedule upgrade steps only on weekends (Sat/Sun)")
	fs.BoolVar(&jsonOut, "json", false, "Output plan as JSON instead of formatted text")
	_ = fs.Parse(os.Args[1:])

	if curRancher == "" || curK8s == "" {
		fmt.Fprintln(os.Stderr, "Error: -c/--current-rancher and -k/--current-k8s are required.")
		fs.Usage()
		os.Exit(1)
	}

	if strings.TrimSpace(downstreamK8s) == "" {
		downstreamK8s = curK8s
	}
	if strings.TrimSpace(targetDownstreamK8s) == "" && strings.TrimSpace(targetK8s) != "" {
		targetDownstreamK8s = targetK8s
	}

	windowHours, err := parseWindowHours(windowRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	curKMaj, curKMin, err := parseK8sMinor(curK8s)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	startK8sFmt := fmt.Sprintf("v%d.%d", curKMaj, curKMin)

	curDSMaj, curDSMin, err := parseK8sMinor(downstreamK8s)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing downstream Kubernetes version: %v\n", err)
		os.Exit(1)
	}
	startDSK8sFmt := fmt.Sprintf("v%d.%d", curDSMaj, curDSMin)

	useConcreteDates := false
	var currentStepTime time.Time
	maintHour, maintMin := 0, 0

	if strings.TrimSpace(maintStart) != "" {
		parsedStart, err := parseMaintStart(maintStart)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		useConcreteDates = true
		maintHour, maintMin = parsedStart.Hour(), parsedStart.Minute()
		currentStepTime = parsedStart
		if weekendsOnly {
			currentStepTime = snapToWeekend(currentStepTime, maintHour, maintMin)
		}
	} else if weekendsOnly {
		useConcreteDates = true
		currentStepTime = snapToWeekend(time.Now(), 0, 0)
	}

	client := newHTTPClient()

	// 1. Discover latest patch per Rancher minor branch directly from SUSE index
	latestOverall, latestByMinor, err := discoverRancherVersions(client)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error discovering Rancher versions: %v\n", err)
		os.Exit(1)
	}

	if strings.EqualFold(strings.TrimSpace(targetRancher), "latest") {
		targetRancher = latestOverall
	}

	curRStr := strings.TrimPrefix(strings.TrimSpace(curRancher), "v")
	tgtRStr := strings.TrimPrefix(strings.TrimSpace(targetRancher), "v")
	curRMaj, curRMin, curRPat := parseSemver(curRStr)
	tgtRMaj, tgtRMin, tgtRPat := parseSemver(tgtRStr)

	if tgtRMaj < curRMaj ||
		(tgtRMaj == curRMaj && tgtRMin < curRMin) ||
		(tgtRMaj == curRMaj && tgtRMin == curRMin && tgtRPat < curRPat) {
		fmt.Fprintf(os.Stderr, "Error: Target Rancher (%s) is older than current (%s).\n", tgtRStr, curRStr)
		os.Exit(1)
	}

	// 2. Build latest-to-latest sequential minor hop list
	hopsList := []string{curRStr}
	curMinorKey := fmt.Sprintf("%d.%d", curRMaj, curRMin)
	if latestCurPatch, ok := latestByMinor[curMinorKey]; ok && latestCurPatch != "" && latestCurPatch != curRStr {
		_, _, latestPatNum := parseSemver(latestCurPatch)
		if latestPatNum > curRPat {
			hopsList = append(hopsList, latestCurPatch)
		}
	}

	if curRMaj == tgtRMaj && curRMin == tgtRMin {
		if tgtRStr != hopsList[len(hopsList)-1] {
			hopsList = append(hopsList, tgtRStr)
		}
	} else {
		for m := curRMin + 1; m < tgtRMin; m++ {
			midKey := fmt.Sprintf("%d.%d", curRMaj, m)
			if midPatch, ok := latestByMinor[midKey]; ok && midPatch != "" {
				hopsList = append(hopsList, midPatch)
			} else {
				fmt.Fprintf(os.Stderr, "Warning: Could not auto-discover latest patch for %s; falling back to %s.0\n", midKey, midKey)
				hopsList = append(hopsList, midKey+".0")
			}
		}
		if tgtRStr != hopsList[len(hopsList)-1] {
			hopsList = append(hopsList, tgtRStr)
		}
	}

	// 3. Fetch and parse all hops concurrently (only parsing OS on the target hop)
	hops := make([]HopData, len(hopsList))
	var wg sync.WaitGroup
	lastIdx := len(hopsList) - 1

	for idx, ver := range hopsList {
		wg.Add(1)
		go func(i int, v string) {
			defer wg.Done()
			needOS := (i == lastIdx && strings.TrimSpace(nodeOS) != "")
			hops[i] = fetchHopData(client, v, needOS)
		}(idx, ver)
	}
	wg.Wait()

	hasFetchErr := false
	for _, h := range hops {
		if h.Err != nil {
			if !hasFetchErr {
				fmt.Fprintln(os.Stderr, "Error: One or more Rancher versions could not be fetched from the support matrix:")
				hasFetchErr = true
			}
			fmt.Fprintf(os.Stderr, "  - %s: %v (%s)\n", h.RequestedVersion, h.Err, h.SourceURL)
		}
	}
	if hasFetchErr {
		fmt.Fprintln(os.Stderr, "Published versions found on SUSE's index:")
		mKeys := make([]string, 0, len(latestByMinor))
		for k := range latestByMinor {
			mKeys = append(mKeys, k)
		}
		sort.Strings(mKeys)
		for _, k := range mKeys {
			fmt.Fprintf(os.Stderr, "  - %s: %s\n", k, latestByMinor[k])
		}
		os.Exit(1)
	}

	// 4. Generate sequential upgrade steps
	elapsedHours := 0
	firstWindowStr := "+0h"
	lastWindowStr := "+0h"
	if useConcreteDates {
		firstWindowStr = currentStepTime.Format("Mon 2006-01-02 15:04")
		lastWindowStr = firstWindowStr
	}

	var steps []UpgradeStep
	stepNum := 1

	addStep := func(action, windowNote string, checks ...string) {
		schedLabel := fmt.Sprintf("+%dh", elapsedHours)
		if useConcreteDates {
			schedLabel = currentStepTime.Format("Mon 2006-01-02 15:04")
		}
		lastWindowStr = schedLabel

		steps = append(steps, UpgradeStep{
			Step:                stepNum,
			Schedule:            schedLabel,
			Action:              action,
			PreChecksAndBackups: checks,
			TestingWindow:       windowNote,
		})

		stepNum++
		elapsedHours += windowHours
		if useConcreteDates {
			currentStepTime = currentStepTime.Add(time.Duration(windowHours) * time.Hour)
			if weekendsOnly {
				currentStepTime = snapToWeekend(currentStepTime, maintHour, maintMin)
			}
		}
	}

	firstHop := hops[0]
	lastHop := hops[lastIdx]
	osStatus := evaluateOS(nodeOS, lastHop.OS)

	for i := 1; i < len(hops); i++ {
		prevHop := hops[i-1]
		nextHop := hops[i]

		_, lowKMin, err := parseK8sMinor(nextHop.K8sLowest)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing lowest K8s for %s: %v\n", nextHop.Version, err)
			os.Exit(1)
		}

		for curKMin < lowKMin {
			nextKMin := curKMin + 1
			addStep(
				fmt.Sprintf("Upgrade Local/Rancher Kubernetes v%d.%d -> v%d.%d (on Rancher %s)", curKMaj, curKMin, curKMaj, nextKMin, prevHop.Version),
				fmt.Sprintf("%d hours soak/validation before next maintenance window", windowHours),
				fmt.Sprintf("Take etcd snapshot AND Rancher backup (Use Rancher Backup Operator %s).", prevHop.BackupOp),
			)
			curKMin = nextKMin
		}

		for curDSMin < lowKMin {
			nextDSMin := curDSMin + 1
			addStep(
				fmt.Sprintf("Upgrade Downstream Cluster Kubernetes v%d.%d -> v%d.%d (managed by Rancher %s)", curDSMaj, curDSMin, curDSMaj, nextDSMin, prevHop.Version),
				fmt.Sprintf("%d hours soak/validation before next maintenance window", windowHours),
				"Take downstream cluster etcd snapshots and workload/persistent volume backups before draining nodes.",
				fmt.Sprintf("Verify CNI, Ingress, and workload API deprecations for v%d.%d in the official SUSE Rancher Support Matrix (%s).", curDSMaj, nextDSMin, nextHop.SourceURL),
			)
			curDSMin = nextDSMin
		}

		bkpAction := fmt.Sprintf("Use Rancher Backup Operator %s for pre-upgrade backup.", prevHop.BackupOp)
		if prevHop.BackupOp != nextHop.BackupOp {
			bkpAction = fmt.Sprintf("Use Rancher Backup Operator %s before upgrading; after Rancher reaches %s, use Rancher Backup Operator %s.", prevHop.BackupOp, nextHop.Version, nextHop.BackupOp)
		}

		addStep(
			fmt.Sprintf("Upgrade Rancher %s -> %s (Local K8s: v%d.%d, Downstream K8s: v%d.%d)", prevHop.Version, nextHop.Version, curKMaj, curKMin, curDSMaj, curDSMin),
			fmt.Sprintf("%d hours soak/validation before next maintenance window", windowHours),
			bkpAction,
			"Wait for downstream cattle-cluster-agent and fleet-agent pods to finish updating and return to Active state.",
		)
	}

	_, finalLowMin, _ := parseK8sMinor(lastHop.K8sLowest)
	_, finalHighMin, _ := parseK8sMinor(lastHop.K8sHighest)

	desiredKMin := finalLowMin
	if strings.TrimSpace(targetK8s) != "" {
		_, tKMin, err := parseK8sMinor(targetK8s)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		if tKMin > finalHighMin {
			fmt.Fprintf(os.Stderr, "Error: Target Kubernetes %s exceeds max supported %s for Rancher %s.\n",
				targetK8s, lastHop.K8sHighest, lastHop.Version)
			os.Exit(1)
		}
		desiredKMin = max(tKMin, finalLowMin)
	}

	for curKMin < desiredKMin {
		nextKMin := curKMin + 1
		addStep(
			fmt.Sprintf("Upgrade Local/Rancher Kubernetes v%d.%d -> v%d.%d (on Rancher %s)", curKMaj, curKMin, curKMaj, nextKMin, lastHop.Version),
			fmt.Sprintf("%d hours soak/validation before next maintenance window", windowHours),
			fmt.Sprintf("Take etcd snapshot AND Rancher backup (Use Rancher Backup Operator %s).", lastHop.BackupOp),
		)
		curKMin = nextKMin
	}

	desiredDSMin := finalLowMin
	if strings.TrimSpace(targetDownstreamK8s) != "" {
		_, tDSMin, err := parseK8sMinor(targetDownstreamK8s)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing target downstream Kubernetes version: %v\n", err)
			os.Exit(1)
		}
		if tDSMin > finalHighMin {
			fmt.Fprintf(os.Stderr, "Error: Target downstream Kubernetes %s exceeds max supported %s for Rancher %s.\n",
				targetDownstreamK8s, lastHop.K8sHighest, lastHop.Version)
			os.Exit(1)
		}
		desiredDSMin = max(tDSMin, finalLowMin)
	}

	for curDSMin < desiredDSMin {
		nextDSMin := curDSMin + 1
		addStep(
			fmt.Sprintf("Upgrade Downstream Cluster Kubernetes v%d.%d -> v%d.%d (managed by Rancher %s)", curDSMaj, curDSMin, curDSMaj, nextDSMin, lastHop.Version),
			fmt.Sprintf("%d hours soak/validation before sign-off", windowHours),
			"Take downstream cluster etcd snapshots and workload/persistent volume backups before upgrading nodes.",
			fmt.Sprintf("Verify CNI, Ingress, and workload compatibility on v%d.%d in the official SUSE Rancher Support Matrix (%s).", curDSMaj, nextDSMin, lastHop.SourceURL),
		)
		curDSMin = nextDSMin
	}

	endK8sFmt := fmt.Sprintf("v%d.%d", curKMaj, curKMin)
	endDSK8sFmt := fmt.Sprintf("v%d.%d", curDSMaj, curDSMin)
	hopVersions := make([]string, len(hops))
	for i, h := range hops {
		hopVersions[i] = h.Version
	}
	hopPathStr := strings.Join(hopVersions, " -> ")

	if steps == nil {
		steps = []UpgradeStep{}
	}

	preUpgradeWarnings := []string{
		fmt.Sprintf("Longhorn: Verify compatibility across your upgrade path (Rancher %s supports Longhorn %s) in the official SUSE Rancher Support Matrix (%s).", lastHop.Version, lastHop.Longhorn, lastHop.SourceURL),
		fmt.Sprintf("Harvester: If running on or managing Harvester clusters, verify CSI/CCM driver and Rancher compatibility in the official SUSE Harvester Support Matrix (%s).", harvesterMatrixURL),
	}

	plan := UpgradePlan{
		Summary: PlanSummary{
			CurrentRancher:         firstHop.Version,
			TargetRancher:          lastHop.Version,
			RancherHopPath:         hopPathStr,
			StartingLocalK8s:       startK8sFmt,
			EndingLocalK8s:         endK8sFmt,
			StartingDownstreamK8s:  startDSK8sFmt,
			EndingDownstreamK8s:    endDSK8sFmt,
			TargetRancherK8sRange:  fmt.Sprintf("%s - %s", lastHop.K8sLowest, lastHop.K8sHighest),
			FirstMaintenanceWindow: firstWindowStr,
			FinalMaintenanceWindow: lastWindowStr,
			WeekendsOnly:           weekendsOnly,
			TestingWindowHours:     windowHours,
			StartingBackupOperator: firstHop.BackupOp,
			TargetBackupOperator:   lastHop.BackupOp,
			TargetLonghornVersions: lastHop.Longhorn,
			OSCheck:                osStatus,
			RancherSupportMatrix:   lastHop.SourceURL,
			HarvesterSupportMatrix: harvesterMatrixURL,
		},
		Steps: steps,
	}



	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(plan)
		return
	}

	fmt.Println("========================================================================")
	fmt.Printf("UPGRADE PLAN: Rancher %s -> %s\n", firstHop.Version, lastHop.Version)
	fmt.Printf("Local K8s: %s -> %s | Downstream K8s: %s -> %s\n", startK8sFmt, endK8sFmt, startDSK8sFmt, endDSK8sFmt)
	fmt.Println("========================================================================")
	fmt.Printf("Rancher Hop Path         : %s\n", hopPathStr)
	fmt.Printf("Target K8s Support Range : %s - %s\n", lastHop.K8sLowest, lastHop.K8sHighest)
	if useConcreteDates {
		fmt.Printf("First Maintenance Window : %s (Weekends only: %v)\n", firstWindowStr, weekendsOnly)
		fmt.Printf("Final Maintenance Window : %s\n", lastWindowStr)
	} else {
		fmt.Printf("Schedule Mode            : Relative offsets (+0h, +%dh, ...)\n", windowHours)
	}
	fmt.Printf("Testing Window / Step    : %d hours\n", windowHours)
	fmt.Printf("Backup Operator (Start)  : %s\n", firstHop.BackupOp)
	fmt.Printf("Backup Operator (Target) : %s\n", lastHop.BackupOp)
	fmt.Printf("Longhorn Compatibility   : %s\n", lastHop.Longhorn)
	fmt.Println("Harvester Compatibility  : Refer to official SUSE Harvester Support Matrix")
	fmt.Printf("OS Compatibility         : %s\n", osStatus)
	fmt.Printf("Rancher Support Matrix   : %s\n", lastHop.SourceURL)
	fmt.Printf("Harvester Support Matrix : %s\n", harvesterMatrixURL)
	fmt.Println("------------------------------------------------------------------------")
	fmt.Println("PRE-UPGRADE WARNINGS:")
  for _, w := range preUpgradeWarnings {
  	fmt.Printf("  ! %s\n", w)
  }
  fmt.Println("------------------------------------------------------------------------")
	if len(steps) == 0 {
		fmt.Println("\nNo upgrades required — your current Rancher, local Kubernetes, and downstream Kubernetes versions are already at target.")
		return
	}
	for _, st := range steps {
		fmt.Printf("\nStep %d [%s]: %s\n", st.Step, st.Schedule, st.Action)
		for _, chk := range st.PreChecksAndBackups {
			fmt.Printf("  - %s\n", chk)
		}
		fmt.Printf("  - Testing Window: %s\n", st.TestingWindow)
	}
	fmt.Println()
}
