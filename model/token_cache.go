package model

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"gorm.io/gorm"
)

const (
	quotaCacheLockWait = 2 * time.Second
	quotaCacheLockTTL  = 30 * time.Second
)

var (
	errQuotaCacheLockUnavailable = errors.New("quota cache lock is unavailable")
	errQuotaCacheLockTimeout     = errors.New("quota cache lock timed out")
)

func (token Token) cacheMAC() (string, error) {
	key := getTokenCacheKey(token.Key)
	token.Key = ""
	token.RemainQuota = 0
	token.UsedQuota = 0
	token.AccessedTime = 0
	if token.AllowIps != nil && *token.AllowIps == "" {
		token.AllowIps = nil
	}
	return authCacheMAC(key, struct {
		Token          Token
		AutoGroups     string
		CacheExpiresAt int64
	}{token, token.AutoGroups, token.CacheExpiresAt})
}

func getTokenCacheKey(key string) string {
	return fmt.Sprintf("token:%s", common.GenerateHMAC(key))
}

// The fence uses the cache key as its hash tag so cacheInitToken's script
// reads both keys from one slot on sharded Redis.
func getTokenCacheFenceKey(key string) string {
	return fmt.Sprintf("token:fence:{%s}", getTokenCacheKey(key))
}

func tokenCacheTTLSeconds() int {
	ttl := common.RedisKeyCacheSeconds()
	if ttl <= 0 {
		return 60
	}
	return ttl
}

// tokenCacheFenceSeconds must outlive a token mutation's database write plus
// any in-flight reader's DB-read-to-cache-init gap. The fence is not deleted
// after commit; it expires naturally so a reader holding a pre-mutation
// snapshot cannot publish it right after the mutation cleared the cache.
// While the fence exists readers simply serve the database without caching.
const tokenCacheFenceSeconds = 10

// invalidateTokenCacheForMutation is called before a token metadata mutation
// writes to the database: it raises the fence and invalidates the cached hash
// (preserving pinned image-task reconciliation ledgers) so no reader can act
// on or re-publish the pre-mutation state.
func invalidateTokenCacheForMutation(key string) error {
	if !common.RedisEnabled || key == "" {
		return nil
	}
	if common.RDB == nil {
		return errors.New("redis is enabled but unavailable")
	}
	ctx := context.Background()
	err := common.RDB.Set(ctx, getTokenCacheFenceKey(key), 1, time.Duration(tokenCacheFenceSeconds)*time.Second).Err()
	if err != nil {
		return err
	}
	return cacheDeleteToken(key)
}

func signTokenForCache(token Token, ttl time.Duration) (Token, error) {
	// RedisHSetObj omits DeletedAt; sign the exact cached representation so
	// soft-deleted disabled ledgers verify while injected Redis DeletedAt
	// fields still fail cacheMAC verification on read.
	token.DeletedAt = gorm.DeletedAt{}
	token.CacheExpiresAt = time.Now().Add(ttl).UnixMilli()
	mac, err := token.cacheMAC()
	if err != nil {
		return Token{}, err
	}
	token.CacheMAC = mac
	token.Clean()
	return token, nil
}

func cacheSetToken(token Token) error {
	ttl := time.Duration(tokenCacheTTLSeconds()) * time.Second
	cacheKey := getTokenCacheKey(token.Key)
	signed, err := signTokenForCache(token, ttl)
	if err != nil {
		return err
	}
	return common.RedisHSetObj(cacheKey, &signed, ttl)
}

func cacheSetTokenIfAbsent(token Token) error {
	ttl := time.Duration(tokenCacheTTLSeconds()) * time.Second
	cacheKey := getTokenCacheKey(token.Key)
	signed, err := signTokenForCache(token, ttl)
	if err != nil {
		return err
	}
	_, err = common.RedisHSetObjIfAbsent(cacheKey, &signed, ttl)
	return err
}

func tokenQuotaCacheGenerationKey(key string) string {
	return fmt.Sprintf("billing:quota-cache-generation:token:%s", common.GenerateHMAC(key))
}

func tokenQuotaCacheGeneration(key string) (int64, error) {
	if !common.RedisEnabled {
		return 0, nil
	}
	if common.RDB == nil {
		return 0, errors.New("redis is enabled but unavailable")
	}
	return common.RedisGeneration(tokenQuotaCacheGenerationKey(key))
}

func tokenQuotaCacheHasPins(key string) (bool, error) {
	if !common.RedisEnabled {
		return false, nil
	}
	if common.RDB == nil {
		return false, errors.New("redis is enabled but unavailable")
	}
	pins, err := common.RDB.SCard(context.Background(), imageTaskTokenQuotaPinsKey(common.GenerateHMAC(key))).Result()
	return pins > 0, err
}

func cacheSetTokenAtGeneration(token Token, generation int64) (bool, error) {
	if !common.RedisEnabled {
		return false, nil
	}
	if common.RDB == nil {
		return false, errors.New("redis is enabled but unavailable")
	}
	fenced, err := common.RDB.Exists(context.Background(), getTokenCacheFenceKey(token.Key)).Result()
	if err != nil {
		return false, err
	}
	if fenced > 0 {
		return false, nil
	}
	tokenHMAC := common.GenerateHMAC(token.Key)
	generationKey := tokenQuotaCacheGenerationKey(token.Key)
	ttl := time.Duration(tokenCacheTTLSeconds()) * time.Second
	signed, err := signTokenForCache(token, ttl)
	if err != nil {
		return false, err
	}
	return common.RedisHSetObjIfGeneration(
		fmt.Sprintf("token:%s", tokenHMAC),
		imageTaskTokenQuotaPinsKey(tokenHMAC),
		imageTaskTokenQuotaInvalidationKey(tokenHMAC),
		generationKey,
		generation,
		&signed,
		ttl,
	)
}

func prepareDisabledTokenCacheMAC(key string, disabledStatus int) (string, string) {
	if !common.RedisEnabled || common.RDB == nil || key == "" {
		return "", ""
	}
	existing, err := cacheGetTokenByKey(key)
	if err != nil {
		return "", ""
	}
	oldMAC := existing.CacheMAC
	updated := *existing
	updated.Status = disabledStatus
	newMAC, err := updated.cacheMAC()
	if err != nil {
		return "", ""
	}
	return oldMAC, newMAC
}

func resignCacheMACIfStatusMatches(cacheKey string, expectedStatus int, expectedOldMAC string, newMAC string) error {
	if !common.RedisEnabled || common.RDB == nil || cacheKey == "" || expectedOldMAC == "" || newMAC == "" || expectedOldMAC == newMAC {
		return nil
	}
	const script = `
if redis.call('EXISTS', KEYS[1]) == 1 and
   redis.call('HGET', KEYS[1], 'Status') == ARGV[1] and
   redis.call('HGET', KEYS[1], 'CacheMAC') == ARGV[2] then
  redis.call('HSET', KEYS[1], 'CacheMAC', ARGV[3])
end
return 1
`
	return common.RDB.Eval(
		context.Background(),
		script,
		[]string{cacheKey},
		strconv.Itoa(expectedStatus),
		expectedOldMAC,
		newMAC,
	).Err()
}

func invalidateTokenQuotaCacheWithStatus(key string, invalidStatus *int) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.RDB == nil {
		return errors.New("redis is enabled but unavailable")
	}
	var oldMAC, newMAC string
	if invalidStatus != nil {
		oldMAC, newMAC = prepareDisabledTokenCacheMAC(key, *invalidStatus)
	}
	tokenHMAC := common.GenerateHMAC(key)
	cacheKey := fmt.Sprintf("token:%s", tokenHMAC)
	_, err := common.RedisHInvalidateWithGeneration(
		cacheKey,
		imageTaskTokenQuotaPinsKey(tokenHMAC),
		imageTaskTokenQuotaInvalidationKey(tokenHMAC),
		tokenQuotaCacheGenerationKey(key),
		time.Duration(imageTaskQuotaCacheHoldSeconds)*time.Second,
		invalidStatus,
	)
	if err != nil {
		return err
	}
	if invalidStatus != nil && oldMAC != "" && newMAC != "" {
		return resignCacheMACIfStatusMatches(cacheKey, *invalidStatus, oldMAC, newMAC)
	}
	return nil
}

func invalidateTokenQuotaCache(key string) error {
	return invalidateTokenQuotaCacheWithStatus(key, nil)
}

func applyTokenQuotaCacheDelta(key string, delta int64) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.RDB == nil {
		return errors.New("redis is enabled but unavailable")
	}
	tokenHMAC := common.GenerateHMAC(key)
	_, err := common.RedisHApplyDeltaAndInvalidateWithGeneration(
		fmt.Sprintf("token:%s", tokenHMAC),
		imageTaskTokenQuotaPinsKey(tokenHMAC),
		imageTaskTokenQuotaInvalidationKey(tokenHMAC),
		tokenQuotaCacheGenerationKey(key),
		time.Duration(imageTaskQuotaCacheHoldSeconds)*time.Second,
		constant.TokenFiledRemainQuota,
		delta,
	)
	return err
}

func applyTokenQuotaCacheDeltaOnce(key string, delta int64, operationKey string) error {
	return applyTokenQuotaCacheDeltaOnceWithLegacyPolicy(key, delta, operationKey, false)
}

func applyTokenQuotaCacheDeltaOnceWithLegacyPolicy(key string, delta int64, operationKey string, allowLegacyDebit bool) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.RDB == nil {
		return errors.New("redis is enabled but unavailable")
	}
	tokenHMAC := common.GenerateHMAC(key)
	_, err := common.RedisHApplyDeltaAndInvalidateWithGenerationOncePolicy(
		fmt.Sprintf("token:%s", tokenHMAC),
		imageTaskTokenQuotaPinsKey(tokenHMAC),
		imageTaskTokenQuotaInvalidationKey(tokenHMAC),
		tokenQuotaCacheGenerationKey(key),
		time.Duration(imageTaskQuotaCacheHoldSeconds)*time.Second,
		constant.TokenFiledRemainQuota,
		delta,
		operationKey,
		30*24*time.Hour,
		allowLegacyDebit,
	)
	return err
}

func cacheDeleteToken(key string) error {
	invalidStatus := common.TokenStatusDisabled
	return invalidateTokenQuotaCacheWithStatus(key, &invalidStatus)
}

func cacheIncrTokenQuota(key string, increment int64) error {
	return applyTokenQuotaCacheDelta(key, increment)
}

func cacheDecrTokenQuota(key string, decrement int64) error {
	return cacheIncrTokenQuota(key, -decrement)
}

func cacheSetTokenField(key string, field string, value string) error {
	cacheKey := getTokenCacheKey(key)
	if field == "Status" {
		if statusInt, parseErr := strconv.Atoi(value); parseErr == nil {
			var existing Token
			if err := common.RedisHGetObj(cacheKey, &existing); err == nil &&
				existing.Id > 0 && existing.CacheExpiresAt > 0 {
				existing.Key = key
				existing.Status = statusInt
				if mac, macErr := existing.cacheMAC(); macErr == nil {
					return common.RDB.HSet(context.Background(), cacheKey,
						"Status", value,
						"CacheMAC", mac,
					).Err()
				}
			}
		}
	}
	return common.RedisHSetField(cacheKey, field, value)
}

// cacheInitToken publishes database metadata when the hash is cold or fails
// verification. Existing quota counters survive repairs because pre-consume
// can update Redis before the database catches up; counters that are no
// longer integers are replaced from the snapshot.
// Returns 0 when fenced, 1 after initialization, or 2 for an existing hash.
func cacheInitToken(token Token) (int, error) {
	if !common.RedisEnabled {
		return 0, nil
	}
	allowIps := ""
	if token.AllowIps != nil {
		allowIps = *token.AllowIps
	}
	cacheKey := getTokenCacheKey(token.Key)
	var existing Token
	readErr := common.RedisHGetObj(cacheKey, &existing)
	if readErr != nil {
		// Decoding stops at the first unreadable field, before CacheMAC.
		existing.CacheMAC, _ = common.RDB.HGet(context.Background(), cacheKey, "CacheMAC").Result()
	}
	existing.Key = token.Key
	existingMAC, macErr := existing.cacheMAC()
	repair := readErr != nil || macErr != nil || !validAuthCacheMAC(existingMAC, existing.CacheMAC, existing.CacheExpiresAt)
	token.CacheExpiresAt = time.Now().Add(time.Duration(tokenCacheTTLSeconds()) * time.Second).UnixMilli()
	mac, err := token.cacheMAC()
	if err != nil {
		return 0, err
	}
	const script = `
if redis.call('EXISTS', KEYS[2]) == 1 then
  return 0
end
local exists = redis.call('EXISTS', KEYS[1])
if exists == 1 and (ARGV[21] ~= 'true' or (redis.call('HGET', KEYS[1], 'CacheMAC') or '') ~= ARGV[22]) then
  redis.call('EXPIRE', KEYS[1], ARGV[18])
  return 2
end
redis.call('HDEL', KEYS[1], 'DeletedAt')
redis.call('HSET', KEYS[1],
  'Id', ARGV[1], 'UserId', ARGV[2], 'Status', ARGV[3], 'Name', ARGV[4],
  'CreatedTime', ARGV[5], 'ExpiredTime', ARGV[7],
  'UnlimitedQuota', ARGV[8], 'ModelLimitsEnabled', ARGV[9], 'ModelLimits', ARGV[10],
  'AllowIps', ARGV[11], 'Group', ARGV[12], 'CrossGroupRetry', ARGV[13],
  'AutoGroups', ARGV[14], 'AllowUserQuotaQuery', ARGV[17],
  'CacheExpiresAt', ARGV[19], 'CacheMAC', ARGV[20])
for _, counter in ipairs({{'AccessedTime', ARGV[6]}, {'RemainQuota', ARGV[15]}, {'UsedQuota', ARGV[16]}}) do
  if not string.match(redis.call('HGET', KEYS[1], counter[1]) or '', '^-?%d+$') then
    redis.call('HSET', KEYS[1], counter[1], counter[2])
  end
end
redis.call('EXPIRE', KEYS[1], ARGV[18])
if exists == 1 then
  return 2
end
return 1`

	return common.RDB.Eval(context.Background(), script, []string{
		cacheKey, getTokenCacheFenceKey(token.Key),
	},
		token.Id, token.UserId, token.Status, token.Name,
		token.CreatedTime, token.AccessedTime, token.ExpiredTime,
		strconv.FormatBool(token.UnlimitedQuota), strconv.FormatBool(token.ModelLimitsEnabled),
		token.ModelLimits, allowIps, token.Group, strconv.FormatBool(token.CrossGroupRetry),
		token.AutoGroups, token.RemainQuota, token.UsedQuota,
		strconv.FormatBool(token.AllowUserQuotaQuery),
		tokenCacheTTLSeconds(),
		token.CacheExpiresAt, mac, strconv.FormatBool(repair), existing.CacheMAC,
	).Int()
}

// cacheGetTokenByKey 从缓存读取 token；不完整的哈希（如仅有配额字段）会被拒绝。
func cacheGetTokenByKey(key string) (*Token, error) {
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var token Token
	if err := common.RedisHGetObj(getTokenCacheKey(key), &token); err != nil {
		return nil, err
	}
	if token.Id <= 0 {
		return nil, fmt.Errorf("token cache is incomplete")
	}
	token.Key = key
	mac, err := token.cacheMAC()
	if err != nil || !validAuthCacheMAC(mac, token.CacheMAC, token.CacheExpiresAt) {
		return nil, fmt.Errorf("token cache integrity check failed")
	}
	return &token, nil
}

func cacheGetTokenByKeyForRead(key string) (*Token, error) {
	hmacKey := common.GenerateHMAC(key)
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var token Token
	err := common.RedisHGetObjIfValid(
		fmt.Sprintf("token:%s", hmacKey),
		imageTaskTokenQuotaInvalidationKey(hmacKey),
		&token,
	)
	if err != nil {
		return nil, err
	}
	if token.Id <= 0 {
		return nil, fmt.Errorf("token cache is incomplete")
	}
	token.Key = key
	mac, err := token.cacheMAC()
	if err != nil || !validAuthCacheMAC(mac, token.CacheMAC, token.CacheExpiresAt) {
		return nil, fmt.Errorf("token cache integrity check failed")
	}
	return &token, nil
}

func ensureTokenQuotaCache(tokenId int, key string) error {
	if !common.RedisEnabled {
		return nil
	}
	var lastErr error
	for attempt := 0; attempt < quotaCachePopulateAttempts; attempt++ {
		if token, err := cacheGetTokenByKey(key); err == nil && token.Id == tokenId {
			return nil
		}

		generation, err := tokenQuotaCacheGeneration(key)
		if err != nil {
			return err
		}
		var token Token
		if err := DB.Unscoped().Where(&Token{Id: tokenId, Key: key}).First(&token).Error; err != nil {
			return err
		}
		if token.DeletedAt.Valid {
			token.Status = common.TokenStatusDisabled
		}
		if _, err := cacheSetTokenAtGeneration(token, generation); err != nil {
			return err
		}
		cached, err := cacheGetTokenByKey(key)
		if err == nil && cached.Id == tokenId {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("token quota cache id mismatch")
		}
	}
	return fmt.Errorf("failed to initialize token quota cache after generation retries: %w", lastErr)
}

// withTokenQuotaCacheLock serializes explicit token edits with durable async
// reservations across gateway nodes. DB-first quota mutations invalidate their
// snapshots by generation and do not replace the pinned reconciliation hash.
func withTokenQuotaCacheLock(key string, fn func() error) error {
	if key == "" {
		return errors.New("token key is required")
	}
	return withQuotaCacheLock(fmt.Sprintf("lock:token-quota:%s", common.GenerateHMAC(key)), fn)
}

func withUserQuotaCacheLock(userId int, fn func() error) error {
	if userId <= 0 {
		return errors.New("user id is required")
	}
	return withQuotaCacheLock(fmt.Sprintf("lock:user-quota:%d", userId), fn)
}

func withImageTaskQuotaCacheLocks(userId int, tokenKey string, fn func() error) error {
	return withUserQuotaCacheLock(userId, func() error {
		if err := reconcileUserBillingAdjustmentCacheLocked(userId); err != nil {
			return fmt.Errorf("reconcile durable user quota cache adjustments before image task: %w", err)
		}
		if tokenKey == "" {
			return fn()
		}
		return withTokenQuotaCacheLock(tokenKey, func() error {
			var token Token
			if err := DB.Unscoped().Where(&Token{Key: tokenKey}).First(&token).Error; err != nil {
				return err
			}
			if err := reconcileTokenBillingAdjustmentCacheLocked(token.Id, tokenKey); err != nil {
				return fmt.Errorf("reconcile durable token quota cache adjustments before image task: %w", err)
			}
			return fn()
		})
	})
}

func withQuotaCacheLock(lockKey string, fn func() error) error {
	if fn == nil {
		return errors.New("quota operation is required")
	}
	if !common.RedisEnabled {
		return fn()
	}
	if common.RDB == nil {
		return fmt.Errorf("%w: redis is enabled but unavailable", errQuotaCacheLockUnavailable)
	}

	ctx, cancel := context.WithTimeout(context.Background(), quotaCacheLockWait)
	defer cancel()
	lockValue := common.GetUUID()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		acquired, err := common.RDB.SetNX(ctx, lockKey, lockValue, quotaCacheLockTTL).Result()
		if err != nil {
			return fmt.Errorf("%w: %v", errQuotaCacheLockUnavailable, err)
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			return errQuotaCacheLockTimeout
		case <-ticker.C:
		}
	}

	defer func() {
		const releaseScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer releaseCancel()
		if err := common.RDB.Eval(releaseCtx, releaseScript, []string{lockKey}, lockValue).Err(); err != nil {
			common.SysLog("failed to release token quota lock: " + err.Error())
		}
	}()
	return fn()
}
