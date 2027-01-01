package store

import (
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// bucketNodes is created by the first save, so it is absent in a new database.
var bucketNodes = []byte("known_nodes")

// KnownNode is what is remembered of a worker node, so that it can be shown while it is down.
type KnownNode struct {
	Details  string    `json:"details"` // its last ClassAd
	LastSeen time.Time `json:"last_seen"`
}

// SaveNodes replaces the saved nodes.
func (s *Store) SaveNodes(nodes map[string]KnownNode) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(bucketNodes); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
			return err
		}
		b, err := tx.CreateBucket(bucketNodes)
		if err != nil {
			return err
		}
		for name, node := range nodes {
			data, err := json.Marshal(node)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(name), data); err != nil {
				return err
			}
		}
		return nil
	})
}

// LoadNodes returns the saved nodes by name.
func (s *Store) LoadNodes() (map[string]KnownNode, error) {
	nodes := make(map[string]KnownNode)
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketNodes)
		if b == nil {
			return nil
		}
		return b.ForEach(func(name, data []byte) error {
			var node KnownNode
			if err := json.Unmarshal(data, &node); err != nil {
				slog.Warn("ignoring an unreadable saved node", "node", string(name), "error", err)
				return nil
			}
			nodes[string(name)] = node
			return nil
		})
	})
	return nodes, err
}
