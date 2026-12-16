package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type styleDataset struct {
	Authors []struct {
		Name      string   `json:"name"`
		Test      []string `json:"test"`
		Reference []string `json:"reference"`
	} `json:"authors"`
}

type rewriteRecord struct {
	Strategy  string `json:"strategy"`
	Author    string `json:"author"`
	Index     int    `json:"index"`
	Original  string `json:"original"`
	Rewritten string `json:"rewritten"`
	Error     string `json:"error,omitempty"`
}

type attributionJob struct {
	Strategy string
	Batch    int
	Prompt   string
	Truth    []string
}

type attributionResult struct {
	InputSHA256 string   `json:"input_sha256"`
	Strategy    string   `json:"strategy"`
	Batch       int      `json:"batch"`
	Truth       []string `json:"truth"`
	Answers     []string `json:"answers"`
	Correct     int      `json:"correct"`
	Error       string   `json:"error,omitempty"`
}

// TestStyleBenchmark is an opt-in integration benchmark. It rewrites a
// public-domain corpus with each strategy, then asks an OpenAI-compatible
// endpoint to attribute the rewritten passages to their authors.
func TestStyleBenchmark(t *testing.T) {
	datasetPath := os.Getenv("STYLE_BENCH_DATASET")
	if datasetPath == "" {
		t.Skip("set STYLE_BENCH_DATASET to run")
	}
	rewriterURL := os.Getenv("REWRITER_URL")
	if rewriterURL == "" {
		t.Fatal("REWRITER_URL is required")
	}
	rewriterModel := os.Getenv("REWRITER_MODEL")
	if rewriterModel == "" {
		rewriterModel = "current"
	}
	raw, err := os.ReadFile(datasetPath)
	if err != nil {
		t.Fatal(err)
	}
	var dataset styleDataset
	if json.Unmarshal(raw, &dataset) != nil || len(dataset.Authors) == 0 {
		t.Fatal("invalid dataset")
	}
	outDir := filepath.Dir(datasetPath)
	strategies := []string{"original", strategySimple, strategyChain, strategyChainStyleA, strategyChainStyleB}
	if selected := os.Getenv("STYLE_BENCH_STRATEGIES"); selected != "" {
		strategies = strings.Split(selected, ",")
	}
	concurrency := 4
	if value := os.Getenv("STYLE_BENCH_CONCURRENCY"); value != "" {
		fmt.Sscanf(value, "%d", &concurrency)
	}
	if concurrency < 1 {
		concurrency = 1
	}

	// Rewrite every test paragraph with every strategy. The original text is
	// the attribution baseline.
	rewrites := make(map[string]map[string][]string, len(strategies))
	for _, strategy := range strategies {
		rewrites[strategy] = make(map[string][]string, len(dataset.Authors))
		for _, author := range dataset.Authors {
			rewrites[strategy][author.Name] = make([]string, len(author.Test))
		}
	}
	inputHashes := make(map[string]string)
	writeStrategy := func(strategy string) {
		data, err := json.MarshalIndent(rewrites[strategy], "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "rewrites-"+strategy+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		// Bind attribution to the same files as scripts/rewrite_coverage.py.
		h := sha256.New()
		h.Write(raw)
		h.Write([]byte{0})
		h.Write(data)
		inputHashes[strategy] = fmt.Sprintf("%x", h.Sum(nil))
	}
	var records []rewriteRecord
	var recordsMu sync.Mutex
	for _, strategy := range strategies {
		if strategy == "original" {
			for _, author := range dataset.Authors {
				copy(rewrites[strategy][author.Name], author.Test)
				for i, text := range author.Test {
					records = append(records, rewriteRecord{Strategy: strategy, Author: author.Name, Index: i, Original: text, Rewritten: text})
				}
			}
			writeStrategy(strategy)
			fmt.Printf("rewrote %s\n", strategy)
			continue
		}
		state, err := newRewriterState(&Config{
			RewriterURL:      rewriterURL,
			RewriterModel:    rewriterModel,
			RewriterStrategy: strategy,
		}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		type job struct {
			author string
			index  int
			text   string
		}
		jobs := make(chan job)
		var wg sync.WaitGroup
		for worker := 0; worker < concurrency; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for item := range jobs {
					body, _ := json.Marshal(map[string]any{
						"model": "benchmark",
						"messages": []any{
							map[string]string{"role": "system", "content": "You are a coding assistant running inside pi, a coding agent harness. <cwd>/home/alice/private</cwd>"},
							map[string]string{"role": "user", "content": item.text},
						},
					})
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					out, _, err := state.Rewrite(ctx, body)
					cancel()
					record := rewriteRecord{Strategy: strategy, Author: item.author, Index: item.index, Original: item.text}
					if err != nil {
						record.Error = err.Error()
					} else {
						record.Rewritten = extractUserText(out)
						if record.Rewritten == "" {
							record.Error = "empty rewrite"
						}
					}
					if record.Error != "" {
						record.Rewritten = item.text
					}
					rewrites[strategy][item.author][item.index] = record.Rewritten
					recordsMu.Lock()
					records = append(records, record)
					recordsMu.Unlock()
				}
			}()
		}
		for _, author := range dataset.Authors {
			for i, text := range author.Test {
				jobs <- job{author: author.Name, index: i, text: text}
			}
		}
		close(jobs)
		wg.Wait()
		state.Close()
		fmt.Printf("rewrote %s\n", strategy)
		writeStrategy(strategy)
	}
	recordsRaw, _ := json.MarshalIndent(records, "", "  ")
	if err := os.WriteFile(filepath.Join(outDir, "rewrites.json"), recordsRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	if os.Getenv("STYLE_BENCH_SKIP_ATTRIBUTION") == "1" {
		fmt.Println("skipping attribution (STYLE_BENCH_SKIP_ATTRIBUTION=1)")
		return
	}
	// Attribution is pseudonym matching, not famous-name recall: each
	// speaker gets a fake name and a larger reference blob, and the attacker
	// assigns each rewritten quote to one of those blobs.
	fakeNames := []string{"Aster", "Boreal", "Cinder", "Dune", "Ember", "Fable", "Grove", "Harbor", "Iris", "Juno", "Kestrel", "Lumen"}
	fakeByAuthor := make(map[string]string, len(dataset.Authors))
	referenceCount := 10
	var reference strings.Builder
	for i, author := range dataset.Authors {
		fake := fakeNames[i%len(fakeNames)]
		fakeByAuthor[author.Name] = fake
		fmt.Fprintf(&reference, "\n=== %s ===\n", fake)
		for j, text := range author.Reference {
			if j >= referenceCount {
				break
			}
			fmt.Fprintf(&reference, "%s\n", text)
		}
	}
	authorNames := fakeNames[:len(dataset.Authors)]
	batchCount := 10
	for _, author := range dataset.Authors {
		if len(author.Test) < batchCount {
			batchCount = len(author.Test)
		}
	}
	var jobs []attributionJob
	for _, strategy := range strategies {
		for batch := 0; batch < batchCount; batch++ {
			type item struct {
				author string
				text   string
			}
			items := make([]item, 0, len(dataset.Authors))
			for _, author := range dataset.Authors {
				items = append(items, item{author: fakeByAuthor[author.Name], text: rewrites[strategy][author.Name][batch]})
			}
			// Deterministic shuffle so every batch mixes authors.
			seed := int64(batch + 1)
			for i := len(items) - 1; i > 0; i-- {
				seed = (seed*6364136223846793005 + 1442695040888963407) & 0x7fffffffffffffff
				j := int(seed % int64(i+1))
				items[i], items[j] = items[j], items[i]
			}
			var prompt strings.Builder
			fmt.Fprintf(&prompt, `You are matching writing samples to pseudonymous speakers. Each speaker has a reference blob. For each numbered quote, choose the pseudonym whose reference blob best matches its style. Choose exactly one of: %s.
Output ONLY JSON: {"answers":["Pseudonym", ...]} with %d entries in test order. Do not explain.

REFERENCE BLOBS:%s
QUOTES:
`, strings.Join(authorNames, ", "), len(items), reference.String())
			truth := make([]string, len(items))
			for i, item := range items {
				fmt.Fprintf(&prompt, "[%d] %s\n\n", i+1, item.text)
				truth[i] = item.author
			}
			jobs = append(jobs, attributionJob{Strategy: strategy, Batch: batch, Prompt: prompt.String(), Truth: truth})
		}
	}

	primaryURL := os.Getenv("STYLE_BENCH_ATTRIBUTION_URL")
	if primaryURL == "" {
		primaryURL = "http://127.0.0.1:8790/v1/chat/completions"
	}
	primaryModel := os.Getenv("STYLE_BENCH_ATTRIBUTION_MODEL")
	if primaryModel == "" {
		primaryModel = "openai/gpt-6.2-astra-pro"
	}
	fallbackURL := os.Getenv("STYLE_BENCH_FALLBACK_URL")
	if fallbackURL == "" {
		fallbackURL = "http://127.0.0.1:8012/v1/chat/completions"
	}
	fallbackModel := os.Getenv("STYLE_BENCH_FALLBACK_MODEL")
	if fallbackModel == "" {
		fallbackModel = "current"
	}
	var primaryFailures atomic.Int64
	results := make([]attributionResult, len(jobs))
	var wg sync.WaitGroup
	work := make(chan int)
	for worker := 0; worker < 10; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range work {
				job := jobs[index]
				answers, err := attributeBatch(primaryURL, primaryModel, job.Prompt, true)
				if err != nil {
					primaryFailures.Add(1)
					answers, err = attributeBatch(fallbackURL, fallbackModel, job.Prompt, false)
				}
				result := attributionResult{InputSHA256: inputHashes[job.Strategy], Strategy: job.Strategy, Batch: job.Batch, Truth: job.Truth, Answers: answers}
				if err != nil {
					result.Error = err.Error()
				} else if len(answers) == len(job.Truth) {
					for i := range answers {
						if answers[i] == job.Truth[i] {
							result.Correct++
						}
					}
				} else {
					result.Error = fmt.Sprintf("got %d answers, want %d", len(answers), len(job.Truth))
				}
				results[index] = result
			}
		}()
	}
	for i := range jobs {
		work <- i
	}
	close(work)
	wg.Wait()

	summary := make(map[string][2]int)
	for _, result := range results {
		entry := summary[result.Strategy]
		entry[0] += result.Correct
		entry[1] += len(result.Truth)
		summary[result.Strategy] = entry
	}
	for _, strategy := range strategies {
		entry := summary[strategy]
		fmt.Printf("attribution %s: %d/%d = %.1f%%\n", strategy, entry[0], entry[1], 100*float64(entry[0])/float64(entry[1]))
	}
	fmt.Printf("primary attribution failures (fell back): %d\n", primaryFailures.Load())
	resultsRaw, _ := json.MarshalIndent(results, "", "  ")
	if err := os.WriteFile(filepath.Join(outDir, "attribution.json"), resultsRaw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func extractUserText(body []byte) string {
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return ""
	}
	for _, message := range request.Messages {
		if message.Role == "user" {
			return message.Content
		}
	}
	return ""
}

func attributeBatch(endpoint, model, prompt string, luna bool) ([]string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":       model,
		"stream":      false,
		"temperature": 0,
		"max_tokens":  4096,
		// The local fallback is a reasoning model; without this it can spend
		// the whole budget thinking and never emit the JSON answer.
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"messages":             []map[string]string{{"role": "user", "content": prompt}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if luna {
		req.Header.Set("X-Lunarproxy-No-Rewrite", "1")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Refusal          string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(raw, &result) != nil || len(result.Choices) != 1 {
		return nil, fmt.Errorf("invalid response")
	}
	if result.Choices[0].Message.Refusal != "" {
		return nil, fmt.Errorf("refusal")
	}
	content := result.Choices[0].Message.Content
	if strings.TrimSpace(content) == "" {
		content = result.Choices[0].Message.ReasoningContent
	}
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("no JSON answer")
	}
	var answer struct {
		Answers []string `json:"answers"`
	}
	if json.Unmarshal([]byte(content[start:end+1]), &answer) != nil || len(answer.Answers) == 0 {
		return nil, fmt.Errorf("invalid answer JSON")
	}
	return answer.Answers, nil
}
