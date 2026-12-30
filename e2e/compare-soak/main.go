// Command compare-soak checks the quiescent Compose workload directly on both
// databases. It never goes through the adapter or prints URIs or documents.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"gopkg.in/yaml.v3"
)

const database = "mongo_adapter_soak"

type target struct {
	Mode, URI string
	Priority  int
}

func endpoints(data []byte) (primary, mirror string, err error) {
	var cfg struct{ Targets []target }
	if yaml.Unmarshal(data, &cfg) == nil && len(cfg.Targets) == 2 {
		a, b := cfg.Targets[0], cfg.Targets[1]
		if a.Priority < b.Priority {
			a, b = b, a
		}
		if a.Mode == "forward" && a.URI == "mongodb://mongodb40:27017" &&
			b.Mode == "parse" && b.URI != "" && b.URI != a.URI {
			return a.URI, b.URI, nil
		}
	}
	return "", "", errors.New("expected the two-target Compose soak configuration")
}

type stream struct {
	cur     *mongo.Cursor
	id      string
	docs    int
	batches int
}

func (s *stream) next(ctx context.Context) (bool, error) {
	if !s.cur.Next(ctx) {
		return false, s.cur.Err()
	}
	id, ok := s.cur.Current.Lookup("_id").StringValueOK()
	if !ok || (s.docs > 0 && id <= s.id) {
		return false, errors.New("expected strictly increasing string _id values")
	}
	s.id = id
	s.docs++
	if s.cur.RemainingBatchLength() == 0 {
		s.batches++
	}
	return true, nil
}

type result struct {
	equal, different, primaryOnly, mirrorOnly int
}

// Merge by key across independent driver batches. One missing document must
// not shift every later pair. Current is valid until that cursor advances.
func compare(ctx context.Context, a, b *stream) (result, error) {
	var r result
	left, err := a.next(ctx)
	if err != nil {
		return r, err
	}
	right, err := b.next(ctx)
	for err == nil && (left || right) {
		switch {
		case !right || (left && a.id < b.id):
			r.primaryOnly++
			left, err = a.next(ctx)
		case !left || b.id < a.id:
			r.mirrorOnly++
			right, err = b.next(ctx)
		default:
			if bytes.Equal(a.cur.Current, b.cur.Current) {
				r.equal++
			} else {
				r.different++
			}
			left, err = a.next(ctx)
			if err == nil {
				right, err = b.next(ctx)
			}
		}
	}
	return r, err
}

func scan(ctx context.Context, a, b *mongo.Database, name string, batch int32) (result, error) {
	opts := options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).
		SetCollation(&options.Collation{Locale: "simple"}).SetBatchSize(batch)
	left, err := a.Collection(name).Find(ctx, bson.D{}, opts)
	if err != nil {
		return result{}, errors.New("primary find failed")
	}
	defer left.Close(ctx)
	right, err := b.Collection(name).Find(ctx, bson.D{}, opts)
	if err != nil {
		return result{}, errors.New("mirror find failed")
	}
	defer right.Close(ctx)
	x, y := &stream{cur: left}, &stream{cur: right}
	r, err := compare(ctx, x, y)
	if err != nil {
		return result{}, errors.New("incomplete scan or invalid string _id order")
	}
	fmt.Printf("collection=%q primary=%d mirror=%d primary_batches=%d mirror_batches=%d equal=%d different=%d primary_only=%d mirror_only=%d\n",
		name, x.docs, y.docs, x.batches, y.batches, r.equal, r.different, r.primaryOnly, r.mirrorOnly)
	return r, nil
}

func run(ctx context.Context, path string, batch int) error {
	if batch < 1 || batch > 1<<31-1 {
		return errors.New("batch-size must be a positive int32")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return errors.New("cannot read configuration")
	}
	primary, mirror, err := endpoints(data)
	if err != nil {
		return err
	}
	var db [2]*mongo.Database
	var names [2][]string
	for i, uri := range []string{primary, mirror} {
		opts := options.Client().ApplyURI(uri).SetRetryWrites(false).SetAppName("compare-soak")
		client, err := mongo.Connect(ctx, opts)
		if err != nil {
			return fmt.Errorf("cannot initialize target %d", i)
		}
		defer client.Disconnect(context.Background())
		db[i] = client.Database(database)
		names[i], err = db[i].ListCollectionNames(ctx, bson.D{})
		if err != nil {
			return fmt.Errorf("cannot list collections on target %d", i)
		}
		slices.Sort(names[i])
	}
	fmt.Printf("database=%s batch_size=%d primary_collections=%q mirror_collections=%q\n", database, batch, names[0], names[1])
	if !slices.Equal(names[0], names[1]) || !slices.Contains(names[0], "orders") {
		return errors.New("collection lists differ or orders is missing")
	}
	var total, differences int
	for _, name := range names[0] {
		r, err := scan(ctx, db[0], db[1], name, int32(batch))
		if err != nil {
			return fmt.Errorf("collection %q: %w", name, err)
		}
		total += r.equal
		differences += r.different + r.primaryOnly + r.mirrorOnly
	}
	if differences != 0 {
		return fmt.Errorf("%d document differences", differences)
	}
	fmt.Printf("MATCH collections=%d documents=%d\n", len(names[0]), total)
	return nil
}

func main() {
	path := flag.String("config", "/etc/mongo-adapter.yaml", "mounted Compose soak YAML")
	batch := flag.Int("batch-size", 16, "maximum documents per cursor batch")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := run(ctx, *path, *batch); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
