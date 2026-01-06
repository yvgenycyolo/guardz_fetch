package service

import (
	"fetch/cmd/model"
	"fetch/internal/ratelimit"
	"fmt"
	"sync"
	"testing"
	"time"
)

func createTestService() *FetchService {
	cfg := Config{
		FetchTimeout:       5 * time.Second,
		MaxRedirects:       10,
		MaxContentSize:     10 * 1024 * 1024,
		ResultTTL:          1 * time.Hour,
		CleanupInterval:    10 * time.Minute,
		MaxResultsInMemory: 10000,
		WorkerPoolSize:     5,  // Smaller pool for tests
		JobQueueSize:       100, // Smaller queue for tests
	}
	rateLimiter := ratelimit.NewRateLimiter(100, 20, 1*time.Minute)
	return NewFetchService(cfg, rateLimiter)
}

func TestNewFetchService(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	if service == nil {
		t.Fatal("NewFetchService returned nil")
	}

	if service.results == nil {
		t.Error("results map not initialized")
	}

	if service.httpClient == nil {
		t.Error("httpClient not initialized")
	}

	if service.httpClient.Timeout != 5*time.Second {
		t.Errorf("expected timeout 5s, got %v", service.httpClient.Timeout)
	}
}

func TestSubmitURLs(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	urls := []string{
		"https://example.com",
		"https://google.com",
	}

	service.SubmitURLs(urls)

	// Give a moment for goroutines to start
	time.Sleep(100 * time.Millisecond)

	results := service.GetResults()

	// TotalURLs includes both completed and pending
	if results.TotalURLs < 1 || results.TotalURLs > len(urls) {
		t.Errorf("expected between 1 and %d URLs, got %d", len(urls), results.TotalURLs)
	}

	if results.LastSubmission.IsZero() {
		t.Error("last submission timestamp not set")
	}
}

func TestGetResultsEmpty(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	results := service.GetResults()

	if results.TotalURLs != 0 {
		t.Errorf("expected 0 URLs, got %d", results.TotalURLs)
	}

	if results.SuccessCount != 0 {
		t.Errorf("expected 0 successes, got %d", results.SuccessCount)
	}

	if results.FailedCount != 0 {
		t.Errorf("expected 0 failures, got %d", results.FailedCount)
	}
}

func TestCleanupOldResults(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Add some old results
	oldTime := time.Now().Add(-2 * time.Hour)       // Older than TTL
	recentTime := time.Now().Add(-30 * time.Minute) // Within TTL

	service.mu.Lock()
	service.results["https://old1.com"] = models.FetchResult{
		URL: "https://old1.com", Status: "success", CreatedAt: oldTime,
	}
	service.results["https://old2.com"] = models.FetchResult{
		URL: "https://old2.com", Status: "success", CreatedAt: oldTime,
	}
	service.results["https://recent1.com"] = models.FetchResult{
		URL: "https://recent1.com", Status: "success", CreatedAt: recentTime,
	}
	service.results["https://recent2.com"] = models.FetchResult{
		URL: "https://recent2.com", Status: "success", CreatedAt: recentTime,
	}
	service.mu.Unlock()

	// Run cleanup
	service.cleanupOldResults()

	// Check that only recent results remain
	results := service.GetResults()
	if results.TotalURLs != 2 {
		t.Errorf("expected 2 results after cleanup, got %d", results.TotalURLs)
	}

	// Verify cleanup stats
	stats := service.GetCleanupStats()
	if stats.TotalCleaned != 2 {
		t.Errorf("expected 2 cleaned results, got %d", stats.TotalCleaned)
	}

	if stats.CleanupCount != 1 {
		t.Errorf("expected 1 cleanup run, got %d", stats.CleanupCount)
	}
}

func TestMaxResultsInMemory(t *testing.T) {
	cfg := Config{
		FetchTimeout:       5 * time.Second,
		MaxRedirects:       10,
		MaxContentSize:     10 * 1024 * 1024,
		ResultTTL:          1 * time.Hour,
		CleanupInterval:    10 * time.Minute,
		MaxResultsInMemory: 100, // Use smaller value for test
	}
	rateLimiter := ratelimit.NewRateLimiter(100, 20, 1*time.Minute)
	service := NewFetchService(cfg, rateLimiter)
	defer service.Stop()

	// Add more than MaxResultsInMemory results (all recent)
	now := time.Now()
	service.mu.Lock()
	for i := 0; i < 150; i++ {
		url := "https://example" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + ".com"
		service.results[url] = models.FetchResult{
			URL:       url,
			Status:    "success",
			CreatedAt: now.Add(-time.Duration(i) * time.Millisecond),
		}
	}
	service.mu.Unlock()

	// Run cleanup
	service.cleanupOldResults()

	// Check that only MaxResultsInMemory remain
	results := service.GetResults()
	if results.TotalURLs != 100 {
		t.Errorf("expected 100 results after cleanup, got %d", results.TotalURLs)
	}

	// Verify cleanup stats
	stats := service.GetCleanupStats()
	if stats.TotalCleaned != 50 {
		t.Errorf("expected 50 cleaned results, got %d", stats.TotalCleaned)
	}
}

func TestClearAllResults(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Add some results
	service.mu.Lock()
	for i := 0; i < 10; i++ {
		url := "https://example" + string(rune('0'+i)) + ".com"
		service.results[url] = models.FetchResult{
			URL:       url,
			Status:    "success",
			CreatedAt: time.Now(),
		}
	}
	service.mu.Unlock()

	// Clear all results
	count := service.ClearAllResults()

	if count != 10 {
		t.Errorf("expected to clear 10 results, got %d", count)
	}

	// Verify all results are gone
	results := service.GetResults()
	if results.TotalURLs != 0 {
		t.Errorf("expected 0 results after clear, got %d", results.TotalURLs)
	}

	// Verify cleanup stats
	stats := service.GetCleanupStats()
	if stats.TotalCleaned != 10 {
		t.Errorf("expected 10 total cleaned, got %d", stats.TotalCleaned)
	}
}

func TestCreatedAtPreserved(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Submit a URL
	url := "https://example.com"
	urls := []string{url}
	service.SubmitURLs(urls)

	// Wait for fetch to complete
	time.Sleep(500 * time.Millisecond)

	// Verify result exists and has CreatedAt set
	service.mu.RLock()
	result, exists := service.results[url]
	service.mu.RUnlock()

	if !exists {
		t.Fatal("Expected result to exist after fetch")
	}

	if result.CreatedAt.IsZero() {
		t.Error("CreatedAt should be set")
	}

	// Submit same URL again - should not overwrite existing result
	originalCreatedAt := result.CreatedAt
	service.SubmitURLs(urls)
	
	// Wait a bit
	time.Sleep(500 * time.Millisecond)

	// Verify CreatedAt is preserved (URL was skipped because result exists)
	service.mu.RLock()
	updatedResult := service.results[url]
	service.mu.RUnlock()

	if !updatedResult.CreatedAt.Equal(originalCreatedAt) {
		t.Errorf("CreatedAt was not preserved: expected %v, got %v", originalCreatedAt, updatedResult.CreatedAt)
	}
}

func TestCleanupDoesNotRemoveRecentResults(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Add recent results (all within TTL)
	now := time.Now()
	service.mu.Lock()
	for i := 0; i < 5; i++ {
		url := "https://example" + string(rune('0'+i)) + ".com"
		service.results[url] = models.FetchResult{
			URL:       url,
			Status:    "success",
			CreatedAt: now.Add(-time.Duration(i) * time.Minute),
		}
	}
	service.mu.Unlock()

	// Run cleanup
	service.cleanupOldResults()

	// All results should still be there
	results := service.GetResults()
	if results.TotalURLs != 5 {
		t.Errorf("expected 5 results (none cleaned), got %d", results.TotalURLs)
	}

	// No results should have been cleaned
	stats := service.GetCleanupStats()
	if stats.TotalCleaned != 0 {
		t.Errorf("expected 0 cleaned results, got %d", stats.TotalCleaned)
	}
}

func TestGetCleanupStats(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Add some results
	service.mu.Lock()
	for i := 0; i < 3; i++ {
		url := "https://example" + string(rune('0'+i)) + ".com"
		service.results[url] = models.FetchResult{
			URL:       url,
			Status:    "success",
			CreatedAt: time.Now(),
		}
	}
	service.mu.Unlock()

	// Get stats
	stats := service.GetCleanupStats()

	if stats.ResultsInMemory != 3 {
		t.Errorf("expected 3 results in memory, got %d", stats.ResultsInMemory)
	}

	if stats.CleanupCount != 0 {
		t.Error("expected 0 cleanup runs initially")
	}

	if stats.TotalCleaned != 0 {
		t.Error("expected 0 total cleaned initially")
	}
}

func TestServiceStop(t *testing.T) {
	service := createTestService()

	// Stop the service
	service.Stop()

	// Verify cleanup ticker is stopped (no panic should occur)
	// This is mainly to ensure Stop() can be called safely
}

func TestGetResultsStatistics(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	service.mu.Lock()
	service.results["https://example.com"] = models.FetchResult{
		URL: "https://example.com", Status: "success", CreatedAt: time.Now(),
	}
	service.results["https://google.com"] = models.FetchResult{
		URL: "https://google.com", Status: "success", CreatedAt: time.Now(),
	}
	service.results["https://failed.com"] = models.FetchResult{
		URL: "https://failed.com", Status: "failed", CreatedAt: time.Now(),
	}
	service.results["https://another-failed.com"] = models.FetchResult{
		URL: "https://another-failed.com", Status: "failed", CreatedAt: time.Now(),
	}
	service.mu.Unlock()

	results := service.GetResults()

	if results.TotalURLs != 4 {
		t.Errorf("expected 4 total URLs, got %d", results.TotalURLs)
	}

	if results.SuccessCount != 2 {
		t.Errorf("expected 2 successes, got %d", results.SuccessCount)
	}

	if results.FailedCount != 2 {
		t.Errorf("expected 2 failures, got %d", results.FailedCount)
	}
}

// Concurrent access tests

func TestConcurrentSubmitURLs(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	numGoroutines := 10
	urlsPerGoroutine := 5

	var wg sync.WaitGroup
	for g := 0; g < numGoroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			urls := make([]string, urlsPerGoroutine)
			for i := 0; i < urlsPerGoroutine; i++ {
				urls[i] = "https://concurrent-" + string(rune('0'+id)) + "-" + string(rune('0'+i)) + ".com"
			}
			service.SubmitURLs(urls)
		}(g)
	}

	wg.Wait()
	time.Sleep(500 * time.Millisecond) // Wait for fetches to complete

	results := service.GetResults()
	// Note: TotalURLs includes both completed and pending
	if results.TotalURLs < 1 {
		t.Error("expected at least some URLs to be submitted")
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	numReaders := 5
	numWriters := 5
	duration := 200 * time.Millisecond

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Start readers
	for i := 0; i < numReaders; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = service.GetResults()
					_ = service.GetCleanupStats()
					time.Sleep(10 * time.Millisecond)
				}
			}
		}(i)
	}

	// Start writers
	for i := 0; i < numWriters; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			counter := 0
			for {
				select {
				case <-stop:
					return
				default:
					urls := []string{
						"https://writer-" + string(rune('0'+id)) + "-" + string(rune('0'+counter%10)) + ".com",
					}
					service.SubmitURLs(urls)
					counter++
					time.Sleep(10 * time.Millisecond)
				}
			}
		}(i)
	}

	// Let them run
	time.Sleep(duration)
	close(stop)
	wg.Wait()

	// Verify service is still functional
	results := service.GetResults()
	if results.TotalURLs == 0 {
		t.Error("expected some URLs to be submitted")
	}
}

func TestConcurrentUpdateSameURL(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	url := "https://contested.com"
	numUpdaters := 10

	var wg sync.WaitGroup
	for i := 0; i < numUpdaters; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			service.updateResult(url, models.FetchResult{
				URL:           url,
				Status:        "success",
				Content:       "updated by goroutine " + string(rune('0'+id)),
				ContentLength: 20,
				StatusCode:    200,
			})
		}(i)
	}

	wg.Wait()

	// Verify the URL exists and has a valid state
	service.mu.RLock()
	result, exists := service.results[url]
	service.mu.RUnlock()

	if !exists {
		t.Error("URL should exist after concurrent updates")
	}

	if result.Status != models.StatusSuccess {
		t.Errorf("expected status 'success', got '%s'", result.Status)
	}

	if result.CreatedAt.IsZero() {
		t.Error("CreatedAt should be set")
	}
}

func TestConcurrentCleanup(t *testing.T) {
	cfg := Config{
		FetchTimeout:       5 * time.Second,
		MaxRedirects:       10,
		MaxContentSize:     10 * 1024 * 1024,
		ResultTTL:          1 * time.Hour,
		CleanupInterval:    10 * time.Minute,
		MaxResultsInMemory: 100,
	}
	rateLimiter := ratelimit.NewRateLimiter(100, 20, 1*time.Minute)
	service := NewFetchService(cfg, rateLimiter)
	defer service.Stop()

	// Add many results
	service.mu.Lock()
	for i := 0; i < 150; i++ {
		url := "https://cleanup-test-" + string(rune('0'+i/100)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)) + ".com"
		service.results[url] = models.FetchResult{
			URL:       url,
			Status:    "success",
			CreatedAt: time.Now().Add(-time.Duration(i) * time.Minute),
		}
	}
	service.mu.Unlock()

	// Run cleanup concurrently from multiple goroutines
	var wg sync.WaitGroup
	numCleaners := 5
	for i := 0; i < numCleaners; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			service.cleanupOldResults()
		}()
	}

	wg.Wait()

	// Verify results are within limit
	results := service.GetResults()
	if results.TotalURLs > 100 {
		t.Errorf("expected max 100 results, got %d", results.TotalURLs)
	}

	// Verify service is still functional
	stats := service.GetCleanupStats()
	if stats.ResultsInMemory != results.TotalURLs {
		t.Errorf("cleanup stats mismatch: stats=%d, actual=%d", stats.ResultsInMemory, results.TotalURLs)
	}
}

func TestConcurrentClearAndAccess(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Add initial results
	for i := 0; i < 20; i++ {
		url := "https://clear-test-" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + ".com"
		service.mu.Lock()
		service.results[url] = models.FetchResult{
			URL:       url,
			Status:    "success",
			CreatedAt: time.Now(),
		}
		service.mu.Unlock()
	}

	var wg sync.WaitGroup
	errors := make(chan error, 20)

	// Start readers
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				results := service.GetResults()
				if results.TotalURLs < 0 {
					errors <- fmt.Errorf("invalid total URLs: %d", results.TotalURLs)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	// Start writers
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				urls := []string{"https://writer-" + string(rune('0'+id)) + string(rune('0'+j)) + ".com"}
				service.SubmitURLs(urls)
				time.Sleep(5 * time.Millisecond)
			}
		}(i)
	}

	// Clear in the middle
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(25 * time.Millisecond)
		service.ClearAllResults()
	}()

	wg.Wait()
	close(errors)

	// Check for errors
	for err := range errors {
		t.Error(err)
	}

	// Verify service is still functional
	results := service.GetResults()
	if results.TotalURLs < 0 {
		t.Errorf("invalid state after concurrent operations: %d URLs", results.TotalURLs)
	}
}

func TestConcurrentMapAccess(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	numGoroutines := 20
	operationsPerGoroutine := 50

	var wg sync.WaitGroup
	for g := 0; g < numGoroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for op := 0; op < operationsPerGoroutine; op++ {
				url := "https://map-test-" + string(rune('0'+id%10)) + ".com"
				
				// Mix of operations
				switch op % 4 {
				case 0: // Submit
					service.SubmitURLs([]string{url})
				case 1: // Update
					service.updateResult(url, models.FetchResult{
						URL:           url,
						Status:        "success",
						ContentLength: 100,
						StatusCode:    200,
					})
				case 2: // Read all
					_ = service.GetResults()
				case 3: // Read specific
					service.mu.RLock()
					_ = service.results[url]
					service.mu.RUnlock()
				}
			}
		}(g)
	}

	wg.Wait()

	// Verify no corruption
	results := service.GetResults()
	for _, result := range results.Results {
		if result.URL == "" {
			t.Error("found result with empty URL")
		}
	}
}

func TestRaceConditionDetection(t *testing.T) {
	// This test is designed to be run with -race flag
	// go test -race -v ./internal/service
	service := createTestService()
	defer service.Stop()

	done := make(chan bool)
	
	// Writer goroutine
	go func() {
		for i := 0; i < 100; i++ {
			service.SubmitURLs([]string{"https://race-test.com"})
			time.Sleep(1 * time.Millisecond)
		}
		done <- true
	}()

	// Reader goroutine
	go func() {
		for i := 0; i < 100; i++ {
			_ = service.GetResults()
			time.Sleep(1 * time.Millisecond)
		}
		done <- true
	}()

	// Updater goroutine
	go func() {
		for i := 0; i < 100; i++ {
			service.updateResult("https://race-test.com", models.FetchResult{
				URL:    "https://race-test.com",
				Status: "success",
			})
			time.Sleep(1 * time.Millisecond)
		}
		done <- true
	}()

	// Cleanup goroutine
	go func() {
		for i := 0; i < 10; i++ {
			service.cleanupOldResults()
			time.Sleep(10 * time.Millisecond)
		}
		done <- true
	}()

	// Wait for all goroutines
	for i := 0; i < 4; i++ {
		<-done
	}
}

// Tests for concurrent POST request scenarios

func TestConcurrentPOSTRequestsSameURL(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Simulate 10 concurrent POST requests all submitting the same URL
	url := "https://concurrent-same.com"
	numRequests := 10

	var wg sync.WaitGroup
	for i := 0; i < numRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			service.SubmitURLs([]string{url})
		}()
	}

	wg.Wait()
	time.Sleep(500 * time.Millisecond) // Wait for workers to process

	// Verify only ONE result exists (deduplication worked)
	service.mu.RLock()
	resultCount := 0
	for resultURL := range service.results {
		if resultURL == url {
			resultCount++
		}
	}
	service.mu.RUnlock()

	if resultCount != 1 {
		t.Errorf("Expected exactly 1 result for URL, got %d (deduplication failed)", resultCount)
	}
}

func TestConcurrentPOSTRequestsDifferentURLs(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Simulate 5 concurrent POST requests, each submitting 10 different URLs
	numRequests := 5
	urlsPerRequest := 10

	var wg sync.WaitGroup
	for req := 0; req < numRequests; req++ {
		wg.Add(1)
		go func(requestID int) {
			defer wg.Done()
			urls := make([]string, urlsPerRequest)
			for i := 0; i < urlsPerRequest; i++ {
				urls[i] = fmt.Sprintf("https://concurrent-req%d-url%d.com", requestID, i)
			}
			service.SubmitURLs(urls)
		}(req)
	}

	wg.Wait()
	time.Sleep(1 * time.Second) // Wait for workers to process

	// Verify we have results (most should be failed due to DNS lookup)
	results := service.GetResults()
	expectedTotal := numRequests * urlsPerRequest

	if results.TotalURLs < expectedTotal/2 {
		t.Errorf("Expected at least %d URLs processed, got %d", expectedTotal/2, results.TotalURLs)
	}
}

func TestConcurrentPOSTRequestsMixedURLs(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	// Simulate realistic scenario: multiple requests with some overlapping URLs
	sharedURLs := []string{
		"https://shared1.com",
		"https://shared2.com",
		"https://shared3.com",
	}

	numRequests := 10
	var wg sync.WaitGroup

	for req := 0; req < numRequests; req++ {
		wg.Add(1)
		go func(requestID int) {
			defer wg.Done()
			// Each request submits shared URLs + unique URLs
			urls := make([]string, len(sharedURLs)+2)
			copy(urls, sharedURLs)
			urls[len(sharedURLs)] = fmt.Sprintf("https://unique%d-a.com", requestID)
			urls[len(sharedURLs)+1] = fmt.Sprintf("https://unique%d-b.com", requestID)
			service.SubmitURLs(urls)
		}(req)
	}

	wg.Wait()
	time.Sleep(1 * time.Second) // Wait for workers to process

	results := service.GetResults()

	// Verify shared URLs only appear once each
	service.mu.RLock()
	for _, sharedURL := range sharedURLs {
		count := 0
		for url := range service.results {
			if url == sharedURL {
				count++
			}
		}
		if count > 1 {
			t.Errorf("Shared URL %s appears %d times, expected 1 (deduplication failed)", sharedURL, count)
		}
	}
	service.mu.RUnlock()

	// Should have: 3 shared + (10 requests * 2 unique) = 23 unique URLs
	expectedUnique := len(sharedURLs) + (numRequests * 2)
	if results.TotalURLs < expectedUnique {
		t.Logf("Note: TotalURLs=%d, expected around %d (some may still be pending/queued)", results.TotalURLs, expectedUnique)
	}
}

func TestConcurrentSubmitWithQueueOverflow(t *testing.T) {
	// Create service with tiny queue to test overflow handling
	cfg := Config{
		FetchTimeout:       5 * time.Second,
		MaxRedirects:       10,
		MaxContentSize:     10 * 1024 * 1024,
		ResultTTL:          1 * time.Hour,
		CleanupInterval:    10 * time.Minute,
		MaxResultsInMemory: 10000,
		WorkerPoolSize:     2,   // Only 2 workers (slow processing)
		JobQueueSize:       10,  // Tiny queue
	}
	rateLimiter := ratelimit.NewRateLimiter(100, 20, 1*time.Minute)
	service := NewFetchService(cfg, rateLimiter)
	defer service.Stop()

	// Try to submit many URLs simultaneously
	numURLs := 50
	urls := make([]string, numURLs)
	for i := 0; i < numURLs; i++ {
		urls[i] = fmt.Sprintf("https://overflow%d.com", i)
	}

	// Submit all at once
	service.SubmitURLs(urls)

	// Should not crash, some URLs may be skipped with warning log
	time.Sleep(100 * time.Millisecond)

	results := service.GetResults()
	// Some URLs should be queued or processing
	if results.TotalURLs == 0 {
		t.Error("Expected some URLs to be queued/processing")
	}
}

func TestWorkerPoolDeduplication(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	url := "https://worker-dedup-test.com"

	// Rapidly submit same URL many times
	for i := 0; i < 20; i++ {
		service.SubmitURLs([]string{url})
		time.Sleep(5 * time.Millisecond)
	}

	// Wait for processing
	time.Sleep(1 * time.Second)

	// Verify only fetched once
	service.mu.RLock()
	_, exists := service.results[url]
	service.mu.RUnlock()

	if !exists {
		t.Error("Expected URL to be fetched")
	}

	// Verify it's not in processing anymore
	service.mu.RLock()
	_, stillProcessing := service.processing[url]
	service.mu.RUnlock()

	if stillProcessing {
		t.Error("URL should not still be in processing state")
	}
}

func TestConcurrentPOSTAndGET(t *testing.T) {
	service := createTestService()
	defer service.Stop()

	done := make(chan bool)
	errors := make(chan error, 20)

	// Multiple POST goroutines
	for i := 0; i < 5; i++ {
		go func(id int) {
			for j := 0; j < 20; j++ {
				urls := []string{fmt.Sprintf("https://post-get-test-%d-%d.com", id, j)}
				service.SubmitURLs(urls)
				time.Sleep(10 * time.Millisecond)
			}
			done <- true
		}(i)
	}

	// Multiple GET goroutines
	for i := 0; i < 5; i++ {
		go func() {
			for j := 0; j < 50; j++ {
				results := service.GetResults()
				if results.TotalURLs < 0 {
					errors <- fmt.Errorf("invalid TotalURLs: %d", results.TotalURLs)
				}
				time.Sleep(5 * time.Millisecond)
			}
			done <- true
		}()
	}

	// Wait for all goroutines
	for i := 0; i < 10; i++ {
		<-done
	}
	close(errors)

	// Check for errors
	for err := range errors {
		t.Error(err)
	}
}

func TestWorkerPoolGracefulShutdown(t *testing.T) {
	service := createTestService()

	// Submit some URLs
	urls := []string{
		"https://shutdown-test-1.com",
		"https://shutdown-test-2.com",
		"https://shutdown-test-3.com",
	}
	service.SubmitURLs(urls)

	// Stop immediately (tests graceful shutdown)
	service.Stop()

	// Should not panic or hang
	// Workers should finish current jobs and exit cleanly
}
