package db

import (
	"encoding/json"

	"github.com/boltdb/bolt"
)

// ReadV2LinkState reads enrolled connections and their application dependencies
// from a single Bolt transaction. The caller decides which IDs it may enroll.
func (client *client) ReadV2LinkState(ids []string) (map[string]ConnectionRequest, map[string]bool, error) {
	connections := make(map[string]ConnectionRequest, len(ids))
	dependencies := make(map[string]bool, len(ids))
	err := client.db.View(func(tx *bolt.Tx) error {
		links := tx.Bucket([]byte(crTableName))
		for _, id := range ids {
			data := links.Get([]byte(id))
			if data == nil {
				continue
			}
			var connection ConnectionRequest
			if err := json.Unmarshal(data, &connection); err != nil {
				return err
			}
			connections[id] = connection
		}
		return tx.Bucket([]byte(aclTableName)).ForEach(func(_, data []byte) error {
			var app struct{ ConnectionID string }
			if err := json.Unmarshal(data, &app); err != nil {
				return err
			}
			if _, enrolled := connections[app.ConnectionID]; enrolled || app.ConnectionID == "all" {
				dependencies[app.ConnectionID] = true
			}
			return nil
		})
	})
	return connections, dependencies, err
}
