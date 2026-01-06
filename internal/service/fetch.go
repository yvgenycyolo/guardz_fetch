package service

import (
	"context"
	"errors"
	models "fetch/cmd/model"
	"fetch/internal/ratelimit"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

// Config holds service configuration
type Config struct {
	FetchTimeout       time.Duration
	MaxRedirects       int
	MaxContentSize     int64
	ResultTTL          time.Duration
	CleanupInterval    time.Duration
	MaxResultsInMemory int
	WorkerPoolSize     int // Number of concurrent fetch workers
	JobQueueSize       int // Size of job queue buffer
}

// FetchService manages URL fetching operations
type FetchService struct {
	mu              sync.RWMutex
	results         map[string]models.FetchResult // URL -> Result (completed fetches only)
	processing      map[string]time.Time          // URL -> started time (currently being fetched)
	lastSubmission  time.Time
	httpClient      *http.Client
	rateLimiter     *ratelimit.RateLimiter
	cleanupTicker   *time.Ticker
	cleanupStopChan chan struct{}
	cleanupStats    models.CleanupStats
	config          Config

	// Worker pool
	jobQueue       chan string    // Channel for URLs to fetch
	workerStopChan chan struct{}  // Signal to stop workers
	workersWg      sync.WaitGroup // Track worker goroutines
}

// NewFetchService creates a new fetch service instance
func NewFetchService(cfg Config, rateLimiter *ratelimit.RateLimiter) *FetchService {
	// Set defaults for worker pool if not configured
	if cfg.WorkerPoolSize <= 0 {
		cfg.WorkerPoolSize = 20 // Default: 20 concurrent workers
	}
	if cfg.JobQueueSize <= 0 {
		cfg.JobQueueSize = 1000 // Default: queue up to 1000 jobs
	}

	fs := &FetchService{
		results:    make(map[string]models.FetchResult),
		processing: make(map[string]time.Time),
		httpClient: &http.Client{
			Timeout: cfg.FetchTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= cfg.MaxRedirects {
					return fmt.Errorf("stopped after %d redirects", cfg.MaxRedirects)
				}
				return nil
			},
		},
		rateLimiter:     rateLimiter,
		cleanupTicker:   time.NewTicker(cfg.CleanupInterval),
		cleanupStopChan: make(chan struct{}),
		jobQueue:        make(chan string, cfg.JobQueueSize),
		workerStopChan:  make(chan struct{}),
		config:          cfg,
	}

	// Start worker pool
	fs.startWorkerPool()

	// Start automatic cleanup goroutine
	go fs.runCleanup()

	return fs
}

// SubmitURLs receives URLs and adds them to the job queue for processing
func (fs *FetchService) SubmitURLs(urls []string) {
	fs.mu.Lock()
	fs.lastSubmission = time.Now()
	fs.mu.Unlock()

	// Add URLs to job queue (deduplication handled by workers)
	for _, url := range urls {
		// Non-blocking send to queue
		select {
		case fs.jobQueue <- url:
			// Successfully queued
		default:
			// Queue is full, log warning
			log.Printf("Warning: Job queue full, skipping URL: %s", url)
		}
	}
}

// fetchURL fetches content from a single URL and updates the result
func (fs *FetchService) fetchURL(url string) {
	startTime := time.Now()

	// Validate URL format
	if url == "" {
		fs.updateResult(url, models.FetchResult{
			URL:      url,
			Status:   models.StatusFailed,
			Error:    "URL is empty",
			Duration: time.Since(startTime).String(),
		})
		return
	}

	// Create a context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), fs.config.FetchTimeout)
	defer cancel()

	// Create HTTP request
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		fs.updateResult(url, models.FetchResult{
			URL:      url,
			Status:   models.StatusFailed,
			Error:    fmt.Sprintf("Failed to create request: %v", err),
			Duration: time.Since(startTime).String(),
		})
		log.Printf("Failed to create request for %s: %v", url, err)
		return
	}

	// Set user agent to identify our service
	req.Header.Set("User-Agent", "URL-Fetch-Service/1.0")

	// Track redirects
	redirectCount := 0
	clientWithRedirectTracking := &http.Client{
		Timeout: fs.httpClient.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			redirectCount = len(via)
			if redirectCount >= fs.config.MaxRedirects {
				return fmt.Errorf("stopped after %d redirects", fs.config.MaxRedirects)
			}
			// Copy user agent to redirect requests
			req.Header.Set("User-Agent", "URL-Fetch-Service/1.0")
			return nil
		},
	}

	// Perform the HTTP request
	resp, err := clientWithRedirectTracking.Do(req)
	if err != nil {
		// Check if error is due to redirect limit
		errMsg := fmt.Sprintf("Failed to fetch URL: %v", err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			errMsg = "Request timeout exceeded"
		}

		fs.updateResult(url, models.FetchResult{
			URL:           url,
			Status:        models.StatusFailed,
			Error:         errMsg,
			Duration:      time.Since(startTime).String(),
			RedirectCount: redirectCount,
		})
		log.Printf("Failed to fetch %s: %v", url, err)
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("Warning: failed to close response body for %s: %v", url, closeErr)
		}
	}()

	// Limit response body size to prevent memory issues
	limitedReader := io.LimitReader(resp.Body, fs.config.MaxContentSize)

	// Read response body
	body, err := io.ReadAll(limitedReader)
	if err != nil {
		fs.updateResult(url, models.FetchResult{
			URL:           url,
			Status:        models.StatusFailed,
			StatusCode:    resp.StatusCode,
			Error:         fmt.Sprintf("Failed to read response body: %v", err),
			Duration:      time.Since(startTime).String(),
			FinalURL:      resp.Request.URL.String(),
			RedirectCount: redirectCount,
		})
		log.Printf("Failed to read body from %s: %v", url, err)
		return
	}

	// Check if we hit the size limit
	if int64(len(body)) >= fs.config.MaxContentSize {
		fs.updateResult(url, models.FetchResult{
			URL:           url,
			Status:        models.StatusFailed,
			StatusCode:    resp.StatusCode,
			Error:         fmt.Sprintf("Response body too large (exceeds %d bytes)", fs.config.MaxContentSize),
			Duration:      time.Since(startTime).String(),
			FinalURL:      resp.Request.URL.String(),
			RedirectCount: redirectCount,
		})
		log.Printf("Response too large for %s", url)
		return
	}

	// Get final URL after redirects
	finalURL := resp.Request.URL.String()

	// Update result with success
	fs.updateResult(url, models.FetchResult{
		URL:           url,
		Status:        models.StatusSuccess,
		Content:       string(body),
		ContentLength: len(body),
		StatusCode:    resp.StatusCode,
		FetchedAt:     time.Now(),
		Duration:      time.Since(startTime).String(),
		FinalURL:      finalURL,
		RedirectCount: redirectCount,
	})

	log.Printf("Successfully fetched %s (status: %d, size: %d bytes, redirects: %d, duration: %s)",
		url, resp.StatusCode, len(body), redirectCount, time.Since(startTime))
}

// updateResult updates a specific result for the given URL
func (fs *FetchService) updateResult(url string, result models.FetchResult) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	// Preserve CreatedAt from original result if it exists, otherwise use processing start time or now
	if existing, exists := fs.results[url]; exists {
		result.CreatedAt = existing.CreatedAt
	} else if startTime, isProcessing := fs.processing[url]; isProcessing {
		result.CreatedAt = startTime
	} else if result.CreatedAt.IsZero() {
		result.CreatedAt = time.Now()
	}

	fs.results[url] = result

	// Remove from processing since it's now complete
	delete(fs.processing, url)
}

// GetResults returns all fetch results with statistics, sorted by creation time
func (fs *FetchService) GetResults() models.FetchResponse {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	// Calculate pending count (URLs currently being processed + queued)
	pendingCount := len(fs.processing)
	queuedCount := len(fs.jobQueue)

	response := models.FetchResponse{
		TotalURLs:      len(fs.results) + pendingCount + queuedCount,
		PendingCount:   pendingCount + queuedCount,
		Results:        make([]models.FetchResult, 0, len(fs.results)),
		LastSubmission: fs.lastSubmission,
	}

	// Copy results from map and calculate statistics
	for _, result := range fs.results {
		response.Results = append(response.Results, result)
		switch result.Status {
		case models.StatusSuccess:
			response.SuccessCount++
		case models.StatusFailed:
			response.FailedCount++
		}
	}

	// Sort results by CreatedAt timestamp to maintain consistent ordering
	for i := 0; i < len(response.Results)-1; i++ {
		for j := i + 1; j < len(response.Results); j++ {
			if response.Results[i].CreatedAt.After(response.Results[j].CreatedAt) {
				response.Results[i], response.Results[j] = response.Results[j], response.Results[i]
			}
		}
	}

	return response
}

// GetResultByURL returns the result for a specific URL
func (fs *FetchService) GetResultByURL(url string) (models.FetchResult, bool) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	result, exists := fs.results[url]
	return result, exists
}

// runCleanup runs periodic cleanup of old results
func (fs *FetchService) runCleanup() {
	for {
		select {
		case <-fs.cleanupTicker.C:
			fs.cleanupOldResults()
		case <-fs.cleanupStopChan:
			fs.cleanupTicker.Stop()
			return
		}
	}
}

// cleanupOldResults removes results older than ResultTTL
func (fs *FetchService) cleanupOldResults() {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	now := time.Now()
	cleaned := 0

	// Remove results older than TTL
	for url, result := range fs.results {
		age := now.Sub(result.CreatedAt)
		if age >= fs.config.ResultTTL {
			delete(fs.results, url)
			cleaned++
		}
	}

	// If still too many results, remove the oldest ones
	if len(fs.results) > fs.config.MaxResultsInMemory {
		// Build a slice to sort by CreatedAt
		type resultWithURL struct {
			url       string
			result    models.FetchResult
			createdAt time.Time
		}

		allResults := make([]resultWithURL, 0, len(fs.results))
		for url, result := range fs.results {
			allResults = append(allResults, resultWithURL{
				url:       url,
				result:    result,
				createdAt: result.CreatedAt,
			})
		}

		// Sort by CreatedAt (oldest first)
		for i := 0; i < len(allResults)-1; i++ {
			for j := i + 1; j < len(allResults); j++ {
				if allResults[i].createdAt.After(allResults[j].createdAt) {
					allResults[i], allResults[j] = allResults[j], allResults[i]
				}
			}
		}

		// Remove oldest entries
		excess := len(fs.results) - fs.config.MaxResultsInMemory
		for i := 0; i < excess; i++ {
			delete(fs.results, allResults[i].url)
			cleaned++
		}
	}

	if cleaned > 0 {
		fs.cleanupStats.LastCleanup = now
		fs.cleanupStats.TotalCleaned += cleaned
		fs.cleanupStats.CleanupCount++
		fs.cleanupStats.ResultsInMemory = len(fs.results)

		log.Printf("Cleanup: Removed %d old results, %d remaining in memory", cleaned, len(fs.results))
	}
}

// ClearAllResults manually clears all results (for testing or admin purposes)
func (fs *FetchService) ClearAllResults() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	count := len(fs.results)
	fs.results = make(map[string]models.FetchResult)
	fs.processing = make(map[string]time.Time)
	fs.cleanupStats.TotalCleaned += count
	fs.cleanupStats.ResultsInMemory = 0

	log.Printf("Manually cleared all %d results", count)
	return count
}

// GetCleanupStats returns cleanup statistics
func (fs *FetchService) GetCleanupStats() models.CleanupStats {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	stats := fs.cleanupStats
	stats.ResultsInMemory = len(fs.results)
	return stats
}

// GetRateLimiter returns the rate limiter
func (fs *FetchService) GetRateLimiter() *ratelimit.RateLimiter {
	return fs.rateLimiter
}

// startWorkerPool starts the worker pool goroutines
func (fs *FetchService) startWorkerPool() {
	for i := 0; i < fs.config.WorkerPoolSize; i++ {
		fs.workersWg.Add(1)
		go fs.worker(i)
	}
	log.Printf("Started worker pool with %d workers", fs.config.WorkerPoolSize)
}

// worker processes URLs from the job queue
func (fs *FetchService) worker(id int) {
	defer fs.workersWg.Done()

	for {
		select {
		case url, ok := <-fs.jobQueue:
			if !ok {
				// Channel closed, worker should exit
				return
			}

			// Check if URL is already being processed or completed
			fs.mu.Lock()
			_, isProcessing := fs.processing[url]
			_, hasResult := fs.results[url]

			if isProcessing {
				// Another worker is already processing this URL, skip
				fs.mu.Unlock()
				continue
			}

			if hasResult {
				// URL already has a result, skip (unless we want to refetch)
				fs.mu.Unlock()
				continue
			}

			// Mark URL as being processed
			fs.processing[url] = time.Now()
			fs.mu.Unlock()

			// Fetch the URL
			fs.fetchURL(url)

		case <-fs.workerStopChan:
			// Stop signal received, worker should exit
			return
		}
	}
}

// Stop gracefully stops the fetch service
func (fs *FetchService) Stop() {
	// Stop cleanup
	close(fs.cleanupStopChan)

	// Stop workers
	close(fs.workerStopChan)

	// Wait for all workers to finish
	fs.workersWg.Wait()

	// Close job queue
	close(fs.jobQueue)

	log.Println("Fetch service stopped")
}
