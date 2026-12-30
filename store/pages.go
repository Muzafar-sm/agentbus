package store

// Giving the record's free pages back to the disk, for a runner whose disk
// is tight (runner/disk.go, 0.7.1 item 14). SQLite reuses the pages a delete
// frees, so the file stops growing, but it never shrinks by itself
// (auto_vacuum is off): a runner's store that once held many turns keeps
// their pages (12-21: 3.6 GB of a 3.9 GB file was free). VACUUM writes the
// file again holding only the pages in use. It holds the write lock while it
// runs, so the runner calls it only while it runs no job.

import "fmt"

// ReturnFreePages writes the record again without its free pages when it has
// any, and answers how many bytes the file shrank by: its pages before less
// its pages after. A record with no free page is left as it is.
func (s *Store) ReturnFreePages() (int64, error) {
	if s.path == "" {
		return 0, ErrNoSize
	}
	free, _, err := s.pages()
	if err != nil {
		return 0, err
	}
	if free == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	var before, pageSize int64
	if err := s.w.QueryRow(`SELECT (SELECT page_count FROM pragma_page_count), (SELECT page_size FROM pragma_page_size)`).Scan(&before, &pageSize); err != nil {
		return 0, fmt.Errorf("store: read the free pages: %w", err)
	}
	// VACUUM may give rows new rowids.
	if err := s.resetSearch(s.w); err != nil {
		return 0, fmt.Errorf("store: return the free pages: %w", err)
	}
	if _, err := s.w.Exec(`VACUUM`); err != nil {
		return 0, fmt.Errorf("store: return the free pages: %w", err)
	}
	// VACUUM in WAL mode writes the new file through the log: the log goes
	// back to nothing once it is copied in.
	if _, err := s.w.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return 0, fmt.Errorf("store: return the free pages: %w", err)
	}
	var after int64
	if err := s.w.QueryRow(`SELECT page_count FROM pragma_page_count`).Scan(&after); err != nil {
		return 0, fmt.Errorf("store: read the free pages: %w", err)
	}
	return max(before-after, 0) * pageSize, nil
}

// pages is the record's free pages and its page size.
func (s *Store) pages() (free, size int64, err error) {
	if err := s.r.QueryRow(`SELECT (SELECT freelist_count FROM pragma_freelist_count), (SELECT page_size FROM pragma_page_size)`).Scan(&free, &size); err != nil {
		return 0, 0, fmt.Errorf("store: read the free pages: %w", err)
	}
	return free, size, nil
}
