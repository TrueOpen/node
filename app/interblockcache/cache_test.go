package interblockcache

import (
	"sync"
	"testing"
	"time"

	storetypes "cosmossdk.io/store/types"
)

// stubStore is a CommitKVStore whose Get can be held between reading the
// value and returning it, to force the fill/write interleaving.
type stubStore struct {
	storetypes.CommitKVStore
	mu   sync.Mutex
	data map[string][]byte

	hold    bool
	read    chan struct{}
	release chan struct{}
}

func newStub() *stubStore {
	return &stubStore{data: map[string][]byte{}, read: make(chan struct{}), release: make(chan struct{})}
}

func (s *stubStore) Get(key []byte) []byte {
	s.mu.Lock()
	v := s.data[string(key)]
	hold := s.hold
	s.hold = false
	s.mu.Unlock()
	if hold {
		close(s.read)
		<-s.release
	}
	return v
}

func (s *stubStore) Set(key, value []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[string(key)] = value
}

func (s *stubStore) Delete(key []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, string(key))
}

// A reader that misses the cache and reads the store just before a write
// must not leave the pre-write value in the cache.
func TestFillCannotOverwriteConcurrentSet(t *testing.T) {
	stub := newStub()
	stub.data["k"] = []byte("old")
	stub.hold = true
	c := NewStore(stub, DefaultSize)

	readerDone := make(chan []byte)
	go func() { readerDone <- c.Get([]byte("k")) }()
	<-stub.read // the reader has read "old" from the store and is about to fill

	writerDone := make(chan struct{})
	go func() {
		c.Set([]byte("k"), []byte("new"))
		close(writerDone)
	}()
	select {
	case <-writerDone:
		t.Fatal("Set finished while a fill was in flight; the fill can then overwrite it")
	case <-time.After(50 * time.Millisecond):
	}

	close(stub.release)
	if got := string(<-readerDone); got != "old" {
		t.Fatalf("reader got %q, want the value it read, %q", got, "old")
	}
	<-writerDone

	if got := string(c.Get([]byte("k"))); got != "new" {
		t.Fatalf("cache holds %q after the write, want %q", got, "new")
	}
}

// The same for Delete: a fill in flight must not resurrect a deleted key.
func TestFillCannotResurrectConcurrentDelete(t *testing.T) {
	stub := newStub()
	stub.data["k"] = []byte("old")
	stub.hold = true
	c := NewStore(stub, DefaultSize)

	readerDone := make(chan []byte)
	go func() { readerDone <- c.Get([]byte("k")) }()
	<-stub.read

	writerDone := make(chan struct{})
	go func() {
		c.Delete([]byte("k"))
		close(writerDone)
	}()
	select {
	case <-writerDone:
		t.Fatal("Delete finished while a fill was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(stub.release)
	<-readerDone
	<-writerDone

	if got := c.Get([]byte("k")); got != nil {
		t.Fatalf("cache returns %q after the delete, want nil", got)
	}
}

func TestGetSetDeleteBasics(t *testing.T) {
	stub := newStub()
	c := NewStore(stub, DefaultSize)
	if c.Get([]byte("a")) != nil {
		t.Fatal("missing key should read nil")
	}
	c.Set([]byte("a"), []byte("1"))
	if string(stub.data["a"]) != "1" || string(c.Get([]byte("a"))) != "1" {
		t.Fatal("Set must write through")
	}
	c.Delete([]byte("a"))
	if _, ok := stub.data["a"]; ok || c.Get([]byte("a")) != nil {
		t.Fatal("Delete must write through")
	}
}
