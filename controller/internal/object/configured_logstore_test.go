package object

import (
	"testing"

	"kontroler-controller/internal/config"
)

func TestNewConfiguredLogStore(t *testing.T) {
	dir := t.TempDir()
	store, err := NewConfiguredLogStore(config.LogStore{
		StoreType: "filesystem", FileSystem: config.FileSystemLogStoreConfig{BaseDir: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fs, ok := store.(*fileSystemLogStore); !ok || fs.baseDir != dir {
		t.Fatalf("log store does not use the configured directory: %v", store)
	}
	for _, cfg := range []config.LogStore{{StoreType: "filesystem"}, {StoreType: "unknown"}} {
		if _, err := NewConfiguredLogStore(cfg); err == nil {
			t.Fatalf("accepted invalid log configuration: %+v", cfg)
		}
	}
	t.Setenv("S3_BUCKETNAME", "")
	if store, err := NewConfiguredLogStore(config.LogStore{StoreType: "s3"}); err != nil || store != nil {
		t.Fatalf("disabled S3 store: store=%v error=%v", store, err)
	}
}
