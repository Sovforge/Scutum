package tests

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	plugins "scutum/cmd/internal/plugins"
	"scutum/cmd/internal/store"
)

type storeKV struct{ st *store.Store }

func (k storeKV) Get(key string) ([]byte, bool, error) {
	v, err := k.st.GetSecret(context.Background(), "plugin_kv/"+key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return v, err == nil, err
}

func (k storeKV) Set(key string, value []byte) error {
	return k.st.SetSecret(context.Background(), "plugin_kv/"+key, value)
}

// Plugin KV values must survive a restart (the in-memory cache is empty
// again, the database isn't).
func TestPluginKVPersists(t *testing.T) {
	st, err := store.New(context.Background(), ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	plugins.SetKVBackend(storeKV{st})
	defer plugins.SetKVBackend(nil)
	plugins.ClearKVStore()
	defer plugins.ClearKVStore()

	plugins.KVSet("hello-plugin/count", "2")
	plugins.ClearKVStore() // restart

	if v, ok := plugins.KVGet("hello-plugin/count"); !ok || v != "2" {
		t.Fatalf("after restart: %q %v", v, ok)
	}
	if _, ok := plugins.KVGet("missing"); ok {
		t.Fatal("missing key found")
	}
}
