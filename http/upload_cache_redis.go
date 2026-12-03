package fbhttp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// redisUploadCache is an upload cache for multi replica deployments.
//
// Two key families back each session:
//
//   - session key: holds the declared Upload-Length and TTLs independently, so
//     PATCH/HEAD can validate the exact session the client got back in the
//     Location header.
//   - index key:  filebrowser:upload:index:<user>|<path> -> session id. It
//     enforces that only one determined session occupies a given user/path
//     pair, atomically, across every replica.
//
// Both keys carry the same TTL, so an abandoned session stops occupying its
// target path as soon as it expires and a new session can take over.
type redisUploadCache struct {
	client *redis.Client
}

func newRedisUploadCache(redisURL string) (*redisUploadCache, error) {
	if redisURL == "" {
		return nil, fmt.Errorf("redis URL is required")
	}

	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("invalid redis URL: %w", err)
	}

	client := redis.NewClient(opts)

	// Test connection
	if err := client.Ping(context.Background()).Err(); err != nil {
		return nil, fmt.Errorf("failed to connect to redis: %w", err)
	}

	return &redisUploadCache{client: client}, nil
}

func (c *redisUploadCache) sessionKey(key uploadKey) string {
	return "filebrowser:upload:session:" + key.String()
}

func (c *redisUploadCache) indexKey(key uploadKey) string {
	return "filebrowser:upload:index:" + strconv.FormatUint(uint64(key.UserID), 10) + "|" + strconv.QuoteToASCII(key.Path)
}

// registerScript makes path occupancy atomic: it succeeds only when no live
// index exists for this user/path pair (or it already names the very same
// session, which keeps a retried POST idempotent). KEYS[1] is the index key,
// ARGV holds [newSessionID, sessionKey, uploadLength, ttlSeconds].
var registerScript = redis.NewScript(`
local occupant = redis.call("GET", KEYS[1])
if occupant ~= false and occupant ~= ARGV[1] then
	return 0
end
redis.call("SET", KEYS[1], ARGV[1], "EX", ARGV[4])
redis.call("SET", ARGV[2], ARGV[3], "EX", ARGV[4])
return 1
`)

// Register stores the upload length. The scoped removal callback is unused by
// the redis backend, which does not delete partial files on eviction; the TTL
// on both the index and session keys still makes stale sessions give way.
func (c *redisUploadCache) Register(key uploadKey, fileSize int64, _ func() error) error {
	ttlSeconds := int64(uploadCacheTTL.Seconds())
	ok, err := registerScript.Run(context.Background(), c.client,
		[]string{c.indexKey(key)},
		key.SessionID, c.sessionKey(key), fileSize, ttlSeconds,
	).Int64()
	if err != nil {
		log.Printf("failed to register upload in redis cache: %v", err)
		return fmt.Errorf("failed to register upload: %w", err)
	}
	if ok == 0 {
		return ErrUploadInProgress
	}
	return nil
}

func (c *redisUploadCache) Complete(key uploadKey) {
	ctx := context.Background()
	// Only release the path occupancy if it still names this session.
	if err := c.client.Watch(ctx, func(tx *redis.Tx) error {
		occupant, err := tx.Get(ctx, c.indexKey(key)).Result()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		if occupant != key.SessionID {
			return nil
		}
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Del(ctx, c.indexKey(key))
			pipe.Del(ctx, c.sessionKey(key))
			return nil
		})
		return err
	}, c.indexKey(key)); err != nil {
		log.Printf("failed to complete upload in redis cache: %v", err)
	}
}

func (c *redisUploadCache) GetLength(key uploadKey) (int64, error) {
	result, err := c.client.Get(context.Background(), c.sessionKey(key)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, fmt.Errorf("no active upload found for the given path")
		}
		return 0, fmt.Errorf("redis error: %w", err)
	}

	size, err := strconv.ParseInt(result, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid upload length in cache: %w", err)
	}

	c.Touch(key)

	return size, nil
}

func (c *redisUploadCache) Touch(key uploadKey) {
	ctx := context.Background()
	ttl := uploadCacheTTL
	pipe := c.client.Pipeline()
	pipe.Expire(ctx, c.sessionKey(key), ttl)
	pipe.Expire(ctx, c.indexKey(key), ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("failed to touch upload in redis cache: %v", err)
	}
}

func (c *redisUploadCache) Close() {
	c.client.Close()
}
