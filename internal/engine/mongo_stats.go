package engine

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// MongoStats is the collection and document count of one MongoDB database.
type MongoStats struct {
	Collections int   `json:"collections"`
	Documents   int64 `json:"documents"`
}

// QueryMongo counts the user collections and documents in one database. It
// uses the MongoDB driver directly, so no password enters a process argument
// and the restore check does not need a shell client.
func QueryMongo(ctx context.Context, src Source) (MongoStats, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	uri := "mongodb://" + net.JoinHostPort(src.Host, strconv.Itoa(src.Port)) + "/"
	opts := options.Client().ApplyURI(uri).SetAuth(options.Credential{
		Username:   src.User,
		Password:   src.Password,
		AuthSource: src.Database,
	})
	client, err := mongo.Connect(opts)
	if err != nil {
		return MongoStats{}, err
	}
	defer client.Disconnect(context.Background())
	if err := client.Ping(ctx, nil); err != nil {
		return MongoStats{}, err
	}
	db := client.Database(src.Database)
	specs, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return MongoStats{}, err
	}
	stats := MongoStats{}
	for _, spec := range specs {
		if spec.Type != "collection" || strings.HasPrefix(spec.Name, "system.") {
			continue
		}
		count, err := db.Collection(spec.Name).CountDocuments(ctx, bson.D{})
		if err != nil {
			return MongoStats{}, err
		}
		stats.Collections++
		stats.Documents += count
	}
	return stats, nil
}
