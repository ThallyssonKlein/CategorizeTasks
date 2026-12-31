// Package state remembers in MongoDB the last classification of each page, so
// a page is not classified twice with the same input. It keeps one document
// per page and lets MongoDB delete the old ones.
package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/time/rate"
)

const (
	// The Atlas free tier allows 100 operations per second.
	mongoOpsPerSecond = 100
	mongoBurst        = 10

	saveTimeout = 5 * time.Second
	// loadTimeout is shorter: the lookup delays the classification, which
	// runs anyway when it fails.
	loadTimeout = 3 * time.Second

	// ttl is how long a page is remembered after its last classification.
	ttl = 90 * 24 * time.Hour
)

// Choice is the option the model picked for one property.
type Choice struct {
	Property string `bson:"property"`
	Option   string `bson:"option"`
}

// Page is the last classification of one page.
type Page struct {
	ID string `bson:"_id"`
	// Time is when it was saved; the TTL index counts from it.
	Time time.Time `bson:"ts"`
	// InputHash is classifier.InputHash of what the model was asked. Empty
	// matches nothing.
	InputHash  string   `bson:"input_hash"`
	Categories []Choice `bson:"categories"`
}

// Store persists the state of pages.
type Store interface {
	// Save replaces whatever was saved for the page.
	Save(ctx context.Context, p Page) error
	// Load returns the saved state of a page; found is false when there is
	// none.
	Load(ctx context.Context, pageID string) (p Page, found bool, err error)
}

// Mongo keeps page states in a MongoDB collection.
type Mongo struct {
	coll    *mongo.Collection
	limiter *rate.Limiter
	// indexed is set once the TTL index is known to exist.
	indexed atomic.Bool
}

// NewMongoFromEnv returns a store when MONGODB_URI is set, or nil when it is
// not (the store is optional). MONGODB_DB defaults to "categorize" and
// MONGODB_PAGES_COLLECTION to "pages". The collection gets a TTL index, so it
// must hold nothing else. The client connects lazily, so this does not block
// on the network.
func NewMongoFromEnv() (*Mongo, error) {
	uri := os.Getenv("MONGODB_URI")
	if uri == "" {
		return nil, nil
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, fmt.Errorf("state: mongo connect: %w", err)
	}
	return &Mongo{
		coll: client.Database(envOr("MONGODB_DB", "categorize")).
			Collection(envOr("MONGODB_PAGES_COLLECTION", "pages")),
		limiter: rate.NewLimiter(mongoOpsPerSecond, mongoBurst),
	}, nil
}

// Save upserts the page. It also creates the TTL index on the first save of
// the process; failing to do so is reported but does not stop the save.
func (m *Mongo) Save(ctx context.Context, p Page) error {
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	indexErr := m.ensureIndex(ctx)
	if err := m.limiter.Wait(ctx); err != nil {
		return errors.Join(indexErr, fmt.Errorf("state: waiting for rate limit: %w", err))
	}
	_, err := m.coll.ReplaceOne(ctx, bson.M{"_id": p.ID}, p, options.Replace().SetUpsert(true))
	if err != nil {
		return errors.Join(indexErr, fmt.Errorf("state: save: %w", err))
	}
	return indexErr
}

func (m *Mongo) ensureIndex(ctx context.Context) error {
	if m.indexed.Load() {
		return nil
	}
	if err := m.limiter.Wait(ctx); err != nil {
		return fmt.Errorf("state: waiting for rate limit: %w", err)
	}
	_, err := m.coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "ts", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(int32(ttl / time.Second)),
	})
	if err != nil {
		return fmt.Errorf("state: create TTL index: %w", err)
	}
	m.indexed.Store(true)
	return nil
}

func (m *Mongo) Load(ctx context.Context, pageID string) (Page, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	if err := m.limiter.Wait(ctx); err != nil {
		return Page{}, false, fmt.Errorf("state: waiting for rate limit: %w", err)
	}
	var p Page
	err := m.coll.FindOne(ctx, bson.M{"_id": pageID}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Page{}, false, nil
	}
	if err != nil {
		return Page{}, false, fmt.Errorf("state: load: %w", err)
	}
	return p, true, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
