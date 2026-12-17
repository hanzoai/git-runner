// Copyright 2023 The Gitea Authors. All rights reserved.
// Copyright 2023 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package artifactcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/luxfi/zapdb"
)

const (
	cacheKeyPrefix = "cache:"
	cacheSeqKey    = "seq:cache"
)

var errCacheNotFound = errors.New("cache not found")

type cacheStore struct {
	db  *zapdb.DB
	seq *zapdb.Sequence
}

func openCacheStore(dir string) (*cacheStore, error) {
	dbDir := filepath.Join(dir, "zapdb")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir zapdb dir: %w", err)
	}
	opts := zapdb.DefaultOptions(dbDir).WithLogger(nil)
	db, err := zapdb.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("open zapdb: %w", err)
	}
	seq, err := db.GetSequence([]byte(cacheSeqKey), 100)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open cache sequence: %w", err)
	}
	return &cacheStore{db: db, seq: seq}, nil
}

func (s *cacheStore) Close() error {
	if s == nil {
		return nil
	}
	var retErr error
	if s.seq != nil {
		if err := s.seq.Release(); err != nil {
			retErr = err
		}
		s.seq = nil
	}
	if s.db != nil {
		if err := s.db.Close(); err != nil && retErr == nil {
			retErr = err
		}
		s.db = nil
	}
	return retErr
}

func cacheRecordKey(id uint64) []byte {
	return []byte(fmt.Sprintf("%s%020d", cacheKeyPrefix, id))
}

func (s *cacheStore) Insert(cache *Cache) error {
	next, err := s.seq.Next()
	if err != nil {
		return fmt.Errorf("next cache id: %w", err)
	}
	cache.ID = next + 1
	return s.Update(cache)
}

func (s *cacheStore) Get(id uint64) (*Cache, error) {
	var cache *Cache
	err := s.db.View(func(txn *zapdb.Txn) error {
		item, err := txn.Get(cacheRecordKey(id))
		if err != nil {
			if errors.Is(err, zapdb.ErrKeyNotFound) {
				return errCacheNotFound
			}
			return err
		}
		return item.Value(func(val []byte) error {
			c := &Cache{}
			if err := json.Unmarshal(val, c); err != nil {
				return err
			}
			cache = c
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return cache, nil
}

func (s *cacheStore) Update(cache *Cache) error {
	data, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("marshal cache: %w", err)
	}
	return s.db.Update(func(txn *zapdb.Txn) error {
		return txn.Set(cacheRecordKey(cache.ID), data)
	})
}

func (s *cacheStore) Delete(id uint64) error {
	return s.db.Update(func(txn *zapdb.Txn) error {
		return txn.Delete(cacheRecordKey(id))
	})
}

func (s *cacheStore) ListAll() ([]*Cache, error) {
	var caches []*Cache
	prefix := []byte(cacheKeyPrefix)
	err := s.db.View(func(txn *zapdb.Txn) error {
		opts := zapdb.DefaultIteratorOptions
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			if err := it.Item().Value(func(val []byte) error {
				c := &Cache{}
				if err := json.Unmarshal(val, c); err != nil {
					return err
				}
				caches = append(caches, c)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return caches, nil
}

func newerCache(a, b *Cache) bool {
	if b == nil {
		return true
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.ID > b.ID
}

// findCache returns the newest completed cache matching repo, version, and one of keys.
// If not found, returns (nil, nil).
func findCache(store *cacheStore, repo string, keys []string, version string) (*Cache, error) {
	all, err := store.ListAll()
	if err != nil {
		return nil, fmt.Errorf("find cache: %w", err)
	}
	var candidates []*Cache
	for _, c := range all {
		if c.Repo == repo && c.Version == version && c.Complete {
			candidates = append(candidates, c)
		}
	}
	for _, prefix := range keys {
		// If a key in the list matches exactly, don't return partial matches.
		var bestExact *Cache
		for _, c := range candidates {
			if c.Key == prefix && newerCache(c, bestExact) {
				bestExact = c
			}
		}
		if bestExact != nil {
			return bestExact, nil
		}
		var bestPrefix *Cache
		for _, c := range candidates {
			if strings.HasPrefix(c.Key, prefix) && newerCache(c, bestPrefix) {
				bestPrefix = c
			}
		}
		if bestPrefix != nil {
			return bestPrefix, nil
		}
	}
	return nil, nil //nolint:nilnil // pre-existing issue from nektos/act
}
