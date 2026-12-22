package fastxivext

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultOAIURL is arXiv's OAI-PMH metadata harvesting endpoint.
const DefaultOAIURL = "https://oaipmh.arxiv.org/oai"

// HarvestOptions configures an incremental or backfilled OAI-PMH harvest run.
type HarvestOptions struct {
	BaseURL    string
	Sets       []string
	Categories []string
	From       string
	Until      string
	Delay      time.Duration
	Client     *http.Client
	OnProgress func(set string, stats HarvestStats)
}

// HarvestStats summarizes one completed or in-progress harvest run.
type HarvestStats struct {
	Pages     int
	Records   int
	Written   int
	Unchanged int
	Removed   int
	Skipped   int
}

type harvestState struct {
	LastHarvest string `json:"last_harvest"`
}

// LastHarvest reads the saved incremental harvest cursor (`YYYY-MM-DD`) from state.json.
func LastHarvest(stateFile string) string {
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		return ""
	}
	var st harvestState
	if err := json.Unmarshal(raw, &st); err != nil {
		return ""
	}
	return strings.TrimSpace(st.LastHarvest)
}

type oaiEnvelope struct {
	ResponseDate string       `xml:"responseDate"`
	Error        *oaiError    `xml:"error"`
	ListRecords  *oaiListRecs `xml:"ListRecords"`
}

type oaiError struct {
	Code    string `xml:"code,attr"`
	Message string `xml:",chardata"`
}

type oaiListRecs struct {
	Records         []oaiRecord `xml:"record"`
	ResumptionToken string      `xml:"resumptionToken"`
}

type oaiRecord struct {
	Header   oaiHeader   `xml:"header"`
	Metadata oaiMetadata `xml:"metadata"`
}

type oaiHeader struct {
	Status     string `xml:"status,attr"`
	Identifier string `xml:"identifier"`
	Datestamp  string `xml:"datestamp"`
}

type oaiMetadata struct {
	ArXiv *oaiArXiv `xml:"arXiv"`
}

type oaiArXiv struct {
	ID         string      `xml:"id"`
	Created    string      `xml:"created"`
	Updated    string      `xml:"updated"`
	Title      string      `xml:"title"`
	Categories string      `xml:"categories"`
	Comments   string      `xml:"comments"`
	JournalRef string      `xml:"journal-ref"`
	DOI        string      `xml:"doi"`
	Abstract   string      `xml:"abstract"`
	Authors    []oaiAuthor `xml:"authors>author"`
}

type oaiAuthor struct {
	Keyname   string `xml:"keyname"`
	Forenames string `xml:"forenames"`
}

type oaiPage struct {
	ResponseDate string
	ErrorCode    string
	ErrorMsg     string
	Token        string
	Records      []oaiParsedRecord
}

type oaiParsedRecord struct {
	Deleted bool
	ID      string
	Paper   Paper
}

func parseOAIPage(data []byte) (oaiPage, error) {
	var env oaiEnvelope
	if err := xml.Unmarshal(data, &env); err != nil {
		return oaiPage{}, fmt.Errorf("parse OAI-PMH XML: %w", err)
	}
	page := oaiPage{ResponseDate: strings.TrimSpace(env.ResponseDate)}
	if env.Error != nil {
		page.ErrorCode = strings.TrimSpace(env.Error.Code)
		page.ErrorMsg = strings.TrimSpace(env.Error.Message)
		return page, nil
	}
	if env.ListRecords == nil {
		return page, nil
	}
	page.Token = strings.TrimSpace(env.ListRecords.ResumptionToken)
	for _, r := range env.ListRecords.Records {
		if strings.EqualFold(strings.TrimSpace(r.Header.Status), "deleted") {
			id := strings.TrimPrefix(strings.TrimSpace(r.Header.Identifier), "oai:arXiv.org:")
			if norm, ok := NormalizeID(id); ok {
				page.Records = append(page.Records, oaiParsedRecord{Deleted: true, ID: norm})
			}
			continue
		}
		if r.Metadata.ArXiv == nil {
			continue
		}
		a := r.Metadata.ArXiv
		authors := make([]string, 0, len(a.Authors))
		for _, au := range a.Authors {
			fore := Squash(au.Forenames)
			key := Squash(au.Keyname)
			switch {
			case fore != "" && key != "":
				authors = append(authors, fore+" "+key)
			case key != "":
				authors = append(authors, key)
			case fore != "":
				authors = append(authors, fore)
			}
		}
		updated := strings.TrimSpace(a.Updated)
		if updated == "" {
			updated = strings.TrimSpace(a.Created)
		}
		p := Paper{
			ID:         strings.TrimSpace(a.ID),
			Title:      Squash(a.Title),
			Authors:    authors,
			Categories: strings.Fields(a.Categories),
			Updated:    updated,
			Comments:   Squash(a.Comments),
			Journal:    Squash(a.JournalRef),
			DOI:        Squash(a.DOI),
			Abstract:   Squash(a.Abstract),
		}
		page.Records = append(page.Records, oaiParsedRecord{Paper: p})
	}
	return page, nil
}

// RunHarvest fetches arXiv metadata via OAI-PMH into corpusDir and updates stateFile.
func RunHarvest(ctx context.Context, corpusDir, stateFile string, opts HarvestOptions) (HarvestStats, error) {
	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = DefaultOAIURL
	}
	sets := opts.Sets
	if len(sets) == 0 {
		sets = DeriveSets(opts.Categories)
	}
	delay := opts.Delay
	if delay == 0 {
		delay = 3 * time.Second
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	if err := os.MkdirAll(corpusDir, 0o755); err != nil {
		return HarvestStats{}, err
	}

	from := opts.From
	if from == "" {
		from = LastHarvest(stateFile)
	}
	var started string
	var stats HarvestStats

	for _, set := range sets {
		reqURL := baseURL + "?verb=ListRecords&metadataPrefix=arXiv&set=" + url.QueryEscape(set)
		if from != "" {
			reqURL += "&from=" + url.QueryEscape(from)
		}
		if opts.Until != "" {
			reqURL += "&until=" + url.QueryEscape(opts.Until)
		}
		for {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			raw, err := fetchOAIWithRetry(ctx, client, reqURL)
			if err != nil {
				return stats, err
			}
			page, err := parseOAIPage(raw)
			if err != nil {
				return stats, err
			}
			stats.Pages++
			if started == "" && len(page.ResponseDate) >= 10 {
				started = page.ResponseDate[:10]
			}
			if page.ErrorCode != "" {
				if page.ErrorCode == "noRecordsMatch" {
					break
				}
				return stats, fmt.Errorf("OAI error %s: %s", page.ErrorCode, page.ErrorMsg)
			}
			for _, rec := range page.Records {
				stats.Records++
				outcome, err := storeHarvestRecord(corpusDir, rec, opts.Categories)
				if err != nil {
					return stats, err
				}
				switch outcome {
				case outcomeWritten:
					stats.Written++
				case outcomeUnchanged:
					stats.Unchanged++
				case outcomeRemoved:
					stats.Removed++
				case outcomeSkipped:
					stats.Skipped++
				}
			}
			if opts.OnProgress != nil {
				opts.OnProgress(set, stats)
			}
			if page.Token == "" {
				break
			}
			reqURL = baseURL + "?verb=ListRecords&resumptionToken=" + url.QueryEscape(page.Token)
			if delay > 0 {
				select {
				case <-ctx.Done():
					return stats, ctx.Err()
				case <-time.After(delay):
				}
			}
		}
	}

	// Only advance incremental cursor when not running a bounded backfill (`--until`).
	if started != "" && opts.Until == "" {
		raw, err := json.MarshalIndent(harvestState{LastHarvest: started}, "", "  ")
		if err != nil {
			return stats, err
		}
		if err := writeFileAtomic(stateFile, append(raw, '\n')); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

type storeOutcome int

const (
	outcomeWritten storeOutcome = iota
	outcomeUnchanged
	outcomeRemoved
	outcomeSkipped
)

func storeHarvestRecord(corpusDir string, rec oaiParsedRecord, categories []string) (storeOutcome, error) {
	if rec.Deleted {
		if err := os.Remove(filepath.Join(corpusDir, RelPath(rec.ID))); err == nil {
			return outcomeRemoved, nil
		}
		return outcomeSkipped, nil
	}
	id, ok := NormalizeID(rec.Paper.ID)
	if !ok {
		return outcomeSkipped, nil
	}
	p := rec.Paper
	p.ID = id
	path := filepath.Join(corpusDir, RelPath(p.ID))
	if !MatchesCategories(p.Categories, categories) {
		if err := os.Remove(path); err == nil {
			return outcomeRemoved, nil
		}
		return outcomeSkipped, nil
	}
	p.CapAuthors()
	md := p.ToMarkdown()
	if old, err := os.ReadFile(path); err == nil && string(old) == md {
		return outcomeUnchanged, nil
	}
	if err := writeFileAtomic(path, []byte(md)); err != nil {
		return outcomeSkipped, err
	}
	return outcomeWritten, nil
}

func fetchOAIWithRetry(ctx context.Context, client *http.Client, reqURL string) ([]byte, error) {
	backoff := 5 * time.Second
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "microPi-fastxiv/1.0")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
		} else {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && readErr == nil {
				return body, nil
			}
			if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				wait := backoff
				if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
					if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
						wait = time.Duration(secs) * time.Second
					}
				}
				if wait > 10*time.Minute {
					wait = 10 * time.Minute
				}
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(wait):
				}
				backoff = min(backoff*2, 5*time.Minute)
				continue
			}
			if readErr != nil {
				lastErr = readErr
			} else {
				return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, reqURL)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
	return nil, fmt.Errorf("giving up on %s: %w", reqURL, lastErr)
}

func writeFileAtomic(path string, data []byte) error {
	return writeFileAtomicMode(path, data, 0o755, 0o644)
}

func writeFileAtomicMode(path string, data []byte, dirMode, fileMode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(fileMode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	committed = true
	return nil
}
