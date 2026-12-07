package common

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/go-redis/redis/v8"
)

var redisDeploymentNamespace atomic.Value

// ConfigureRedisNamespace is called before Redis clients or business workers
// start. The fixed restore executor distributes this durable deployment ID.
func ConfigureRedisNamespace(id string) error {
	if id == "" {
		redisDeploymentNamespace.Store("")
		return nil
	}
	if len(id) > 128 || strings.ContainsAny(id, "*?[]\\:{} \t\r\n") {
		return errors.New("invalid Redis deployment namespace")
	}
	redisDeploymentNamespace.Store("new-api:deployment:" + id + ":")
	return nil
}

func RedisNamespace() string {
	value, _ := redisDeploymentNamespace.Load().(string)
	return value
}

// RedisConnection preserves namespace handling for pinned wallet operations.
// go-redis v8 deliberately does not inherit Client hooks on Conn().
func RedisConnection(ctx context.Context) *redis.Conn {
	connection := RDB.Conn(ctx)
	connection.AddHook(redisNamespaceHook{})
	return connection
}

type redisNamespaceHook struct{ prefix string }
type redisNamespaceArguments struct{}
type namespacedRedisCommand struct {
	command redis.Cmder
	args    []any
	prefix  string
}

func (hook redisNamespaceHook) BeforeProcess(ctx context.Context, command redis.Cmder) (context.Context, error) {
	if hook.prefix == "" {
		hook.prefix = RedisNamespace()
	}
	if hook.prefix == "" {
		return ctx, nil
	}
	original := append([]any(nil), command.Args()...)
	if err := hook.namespace(command); err != nil {
		copy(command.Args(), original)
		return ctx, err
	}
	return context.WithValue(ctx, redisNamespaceArguments{}, []namespacedRedisCommand{{command, original, hook.prefix}}), nil
}

func (hook redisNamespaceHook) AfterProcess(ctx context.Context, command redis.Cmder) error {
	hook.restore(ctx)
	return nil
}

func (hook redisNamespaceHook) BeforeProcessPipeline(ctx context.Context, commands []redis.Cmder) (context.Context, error) {
	if hook.prefix == "" {
		hook.prefix = RedisNamespace()
	}
	if hook.prefix == "" {
		return ctx, nil
	}
	original := make([]namespacedRedisCommand, 0, len(commands))
	for _, command := range commands {
		original = append(original, namespacedRedisCommand{command, append([]any(nil), command.Args()...), hook.prefix})
		if err := hook.namespace(command); err != nil {
			for _, entry := range original {
				copy(entry.command.Args(), entry.args)
			}
			return ctx, err
		}
	}
	return context.WithValue(ctx, redisNamespaceArguments{}, original), nil
}

func (hook redisNamespaceHook) AfterProcessPipeline(ctx context.Context, commands []redis.Cmder) error {
	hook.restore(ctx)
	return nil
}

func (hook redisNamespaceHook) restore(ctx context.Context) {
	commands, _ := ctx.Value(redisNamespaceArguments{}).([]namespacedRedisCommand)
	for _, entry := range commands {
		copy(entry.command.Args(), entry.args)
		if scan, ok := entry.command.(*redis.ScanCmd); ok && scan.Name() == "scan" && scan.Err() == nil {
			keys, cursor := scan.Val()
			for i, key := range keys {
				keys[i] = strings.TrimPrefix(key, entry.prefix)
			}
			scan.SetVal(keys, cursor)
		}
	}
}

// Keep this explicit: an unclassified future command must never silently
// escape a deployment's keyspace. Lua scripts receive namespaced KEYS only.
func (hook redisNamespaceHook) namespace(command redis.Cmder) error {
	args := command.Args()
	positions := []int{}
	switch command.Name() {
	case "ping", "info", "time", "auth", "select", "hello", "client", "multi", "exec", "discard", "quit", "publish":
		return nil // Pub/Sub names are explicitly namespaced at their call site.
	case "script":
		if len(args) > 1 && (strings.EqualFold(fmt.Sprint(args[1]), "load") || strings.EqualFold(fmt.Sprint(args[1]), "exists")) {
			return nil
		}
		return errors.New("Redis script administration is not permitted on the application client")
	case "eval", "evalsha":
		if len(args) < 3 {
			return errors.New("invalid Redis script arguments")
		}
		count, err := strconv.Atoi(fmt.Sprint(args[2]))
		if err != nil || count < 0 || count > len(args)-3 {
			return errors.New("invalid Redis script key count")
		}
		for i := range count {
			positions = append(positions, i+3)
		}
	case "del", "unlink", "exists", "mget", "touch":
		for i := 1; i < len(args); i++ {
			positions = append(positions, i)
		}
	case "get", "set", "setnx", "setex", "psetex", "getset", "getdel", "getex", "incr", "incrby", "decr", "decrby", "ttl", "pttl", "expire", "pexpire", "expireat", "pexpireat", "persist", "type", "hget", "hgetall", "hset", "hmset", "hmget", "hdel", "hexists", "hincrby", "hlen", "hkeys", "sadd", "smembers", "srem", "scard", "sismember", "lpush", "rpush", "lpop", "rpop", "lrange", "llen", "zadd", "zrem", "zrange", "zrangebyscore", "zcard", "zcount", "zremrangebyscore":
		positions = append(positions, 1)
	case "scan":
		for i := 2; i+1 < len(args); i++ {
			if strings.EqualFold(fmt.Sprint(args[i]), "match") {
				positions = append(positions, i+1)
				break
			}
		}
		if len(positions) == 0 {
			return errors.New("application Redis scans require a namespace pattern")
		}
	default:
		return fmt.Errorf("Redis command %s has no deployment keyspace policy", command.Name())
	}
	for _, position := range positions {
		if position >= len(args) {
			return errors.New("invalid Redis command arguments")
		}
		key, ok := args[position].(string)
		if !ok {
			return errors.New("Redis application keys must be strings")
		}
		args[position] = hook.prefix + key
	}
	return nil
}

// ClearRedisDeploymentCaches deletes only this deployment's keys. SCAN and
// deletion use the same immutable namespace hook, including pipeline commands.
func ClearRedisDeploymentCaches(ctx context.Context) error {
	if !RedisEnabled || RDB == nil {
		return nil
	}
	if RedisNamespace() == "" {
		return errors.New("Redis deployment namespace is unavailable")
	}
	var cursor uint64
	for {
		keys, next, err := RDB.Scan(ctx, cursor, "*", 256).Result()
		if err != nil {
			return errors.New("cannot read deployment Redis caches after restoration")
		}
		if len(keys) > 0 {
			if err := RDB.Unlink(ctx, keys...).Err(); err != nil {
				return errors.New("cannot invalidate deployment Redis caches after restoration")
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}
