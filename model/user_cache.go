package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

var scheduleQuotaCacheRefresh = func(refresh func()) {
	gopool.Go(refresh)
}

const userCacheSchemaVersion = 2

type UserBase struct {
	Id             int    `json:"id"`
	Group          string `json:"group"`
	Email          string `json:"email"`
	Quota          int    `json:"quota"`
	Status         int    `json:"status"`
	Role           int    `json:"role"`
	Username       string `json:"username"`
	Setting        string `json:"setting"`
	AuthVersion    int64  `json:"-"`
	CacheSchema    int    `json:"-"`
	CacheExpiresAt int64  `json:"-"`
	CacheMAC       string `json:"-"`
}

func (user UserBase) cacheMAC() (string, error) {
	user.Quota = 0
	return authCacheMAC(getUserCacheKey(user.Id), struct {
		User           UserBase
		AuthVersion    int64
		CacheSchema    int
		CacheExpiresAt int64
	}{user, user.AuthVersion, user.CacheSchema, user.CacheExpiresAt})
}

const quotaCachePopulateAttempts = 3

func (user *UserBase) WriteContext(c *gin.Context) {
	common.SetContextKey(c, constant.ContextKeyUserGroup, user.Group)
	common.SetContextKey(c, constant.ContextKeyUserQuota, user.Quota)
	common.SetContextKey(c, constant.ContextKeyUserStatus, user.Status)
	common.SetContextKey(c, constant.ContextKeyUserEmail, user.Email)
	common.SetContextKey(c, constant.ContextKeyUserName, user.Username)
	common.SetContextKey(c, constant.ContextKeyUserSetting, user.GetSetting())
}

func (user *UserBase) GetSetting() dto.UserSetting {
	setting := dto.UserSetting{}
	if user.Setting != "" {
		err := common.Unmarshal([]byte(user.Setting), &setting)
		if err != nil {
			common.SysLog(common.LogText("failed to unmarshal setting: %s", err.Error()))
		}
	}
	return setting
}

// getUserCacheKey returns the key for user cache
func getUserCacheKey(userId int) string {
	return fmt.Sprintf("user:%d", userId)
}

func userQuotaCacheGenerationKey(userId int) string {
	return fmt.Sprintf("billing:quota-cache-generation:user:%d", userId)
}

func userQuotaCacheGeneration(userId int) (int64, error) {
	if !common.RedisEnabled {
		return 0, nil
	}
	if common.RDB == nil {
		return 0, fmt.Errorf("redis is enabled but unavailable")
	}
	return common.RedisGeneration(userQuotaCacheGenerationKey(userId))
}

func userQuotaCacheHasPins(userId int) (bool, error) {
	if !common.RedisEnabled {
		return false, nil
	}
	if common.RDB == nil {
		return false, fmt.Errorf("redis is enabled but unavailable")
	}
	pins, err := common.RDB.SCard(context.Background(), imageTaskUserQuotaPinsKey(userId)).Result()
	return pins > 0, err
}

func userCacheTTLSeconds() int {
	ttl := common.RedisKeyCacheSeconds()
	if ttl <= 0 {
		return 60
	}
	return ttl
}

func prepareDisabledUserCacheMAC(userId int, disabledStatus int) (string, string) {
	if !common.RedisEnabled || common.RDB == nil || userId <= 0 {
		return "", ""
	}
	existing, err := cacheGetUserBase(userId)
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

func invalidateUserQuotaCacheWithStatus(userId int, invalidStatus *int) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.RDB == nil {
		return fmt.Errorf("redis is enabled but unavailable")
	}
	var oldMAC, newMAC string
	if invalidStatus != nil {
		oldMAC, newMAC = prepareDisabledUserCacheMAC(userId, *invalidStatus)
	}
	cacheKey := getUserCacheKey(userId)
	_, err := common.RedisHInvalidateWithGeneration(
		cacheKey,
		imageTaskUserQuotaPinsKey(userId),
		imageTaskUserQuotaInvalidationKey(userId),
		userQuotaCacheGenerationKey(userId),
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

func invalidateUserQuotaCache(userId int) error {
	return invalidateUserQuotaCacheWithStatus(userId, nil)
}

func applyUserQuotaCacheDelta(userId int, delta int64) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.RDB == nil {
		return fmt.Errorf("redis is enabled but unavailable")
	}
	_, err := common.RedisHApplyDeltaAndInvalidateWithGeneration(
		getUserCacheKey(userId),
		imageTaskUserQuotaPinsKey(userId),
		imageTaskUserQuotaInvalidationKey(userId),
		userQuotaCacheGenerationKey(userId),
		time.Duration(imageTaskQuotaCacheHoldSeconds)*time.Second,
		"Quota",
		delta,
	)
	return err
}

func applyUserQuotaCacheDeltaOnce(userId int, delta int64, operationKey string) error {
	return applyUserQuotaCacheDeltaOnceWithLegacyPolicy(userId, delta, operationKey, false)
}

func applyUserQuotaCacheDeltaOnceWithLegacyPolicy(userId int, delta int64, operationKey string, allowLegacyDebit bool) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.RDB == nil {
		return fmt.Errorf("redis is enabled but unavailable")
	}
	_, err := common.RedisHApplyDeltaAndInvalidateWithGenerationOncePolicy(
		getUserCacheKey(userId),
		imageTaskUserQuotaPinsKey(userId),
		imageTaskUserQuotaInvalidationKey(userId),
		userQuotaCacheGenerationKey(userId),
		time.Duration(imageTaskQuotaCacheHoldSeconds)*time.Second,
		"Quota",
		delta,
		operationKey,
		30*24*time.Hour,
		allowLegacyDebit,
	)
	return err
}

// invalidateUserCache clears user cache
func invalidateUserCache(userId int) error {
	invalidStatus := common.UserStatusDisabled
	return invalidateUserQuotaCacheWithStatus(userId, &invalidStatus)
}

func populateUserCache(user User) error {
	if !common.RedisEnabled {
		return nil
	}
	return writeUserCache(user.ToBaseUser(), true)
}

func populateUserCacheAtGeneration(user User, generation int64) (bool, error) {
	if !common.RedisEnabled {
		return false, nil
	}
	base := user.ToBaseUser()
	if base.AuthVersion <= 0 {
		return false, fmt.Errorf("invalid user auth version")
	}
	floor, err := getUserAuthVersionFloor(user.Id)
	if err != nil {
		return false, err
	}
	if floor > base.AuthVersion {
		return false, ErrUserAuthCachePending
	}
	ttl := time.Duration(userCacheTTLSeconds()) * time.Second
	base.CacheExpiresAt = time.Now().Add(ttl).UnixMilli()
	mac, err := base.cacheMAC()
	if err != nil {
		return false, err
	}
	base.CacheMAC = mac
	return common.RedisHSetObjIfGeneration(
		getUserCacheKey(user.Id),
		imageTaskUserQuotaPinsKey(user.Id),
		imageTaskUserQuotaInvalidationKey(user.Id),
		userQuotaCacheGenerationKey(user.Id),
		generation,
		base,
		ttl,
	)
}

// updateUserCache refreshes non-quota user cache fields.
// Quota is maintained by atomic quota delta paths and must not be overwritten
// by stale user snapshots from profile/settings updates.
func updateUserCache(user User) error {
	if !common.RedisEnabled {
		return nil
	}
	return writeUserCache(user.ToBaseUser(), false)
}

// GetUserCache gets complete user cache from hash
func GetUserCache(userId int) (*UserBase, error) {
	// Try getting from Redis first
	userCache, err := cacheGetUserBaseForRead(userId)
	if err == nil && (common.BatchUpdateEnabled || (userCache.Status == common.UserStatusEnabled && userCache.Quota > 0)) {
		return userCache, nil
	}
	cachedForConfirmation := userCache

	generation, generationErr := userQuotaCacheGeneration(userId)

	// Redis misses and read failures both fall back to the shared database. A
	// version fence newer than the database is the one exception: allowing that
	// snapshot would re-authorize a user while a restrictive update is pending.
	user, err := GetUserById(userId, false)
	if err != nil {
		return nil, err
	}
	if common.RedisEnabled {
		floor, floorErr := getUserAuthVersionFloor(userId)
		if floorErr == nil && floor > user.AuthVersion {
			return nil, ErrUserAuthCachePending
		}
		if cachedForConfirmation != nil &&
			(cachedForConfirmation.Quota != user.Quota || cachedForConfirmation.Status != user.Status) {
			if cacheErr := invalidateUserQuotaCache(userId); cacheErr != nil {
				common.SysLog(common.LogText("failed to invalidate stale user cache after DB confirmation: %s", cacheErr.Error()))
			}
			generationErr = fmt.Errorf("stale cache invalidated")
		}
		if generationErr == nil {
			populated, err := populateUserCacheAtGeneration(*user, generation)
			if err != nil {
				if errors.Is(err, ErrUserAuthCachePending) {
					return nil, err
				}
				common.SysLog(common.LogText("failed to synchronously populate user cache: %s", err.Error()))
			} else if !populated {
				// If the hash already existed (for example tampered/expired metadata
				// or an unreadable Quota counter), repair metadata and MAC on unpinned
				// hashes without overwriting an existing numeric Quota counter.
				if currentGen, genErr := userQuotaCacheGeneration(userId); genErr == nil && currentGen == generation {
					if pinned, pinErr := userQuotaCacheHasPins(userId); pinErr == nil && !pinned {
						if repairErr := writeUserCache(user.ToBaseUser(), true); repairErr != nil {
							if errors.Is(repairErr, ErrUserAuthCachePending) {
								return nil, repairErr
							}
							common.SysLog(common.LogText("failed to repair user cache: %s", repairErr.Error()))
						}
					}
				}
			}
		}
	}
	return user.ToBaseUser(), nil
}

func verifyUserBaseCache(userId int, userCache *UserBase) (*UserBase, error) {
	if userCache.Id != userId || userCache.CacheSchema != userCacheSchemaVersion || userCache.AuthVersion <= 0 {
		return nil, fmt.Errorf("user cache schema is stale")
	}
	mac, err := userCache.cacheMAC()
	if err != nil || !validAuthCacheMAC(mac, userCache.CacheMAC, userCache.CacheExpiresAt) {
		return nil, fmt.Errorf("user cache integrity check failed")
	}
	floor, err := getUserAuthVersionFloor(userId)
	if err != nil {
		return nil, err
	}
	if floor > userCache.AuthVersion {
		return nil, ErrUserAuthCachePending
	}
	return userCache, nil
}

func cacheGetUserBaseForRead(userId int) (*UserBase, error) {
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var userCache UserBase
	err := common.RedisHGetObjIfValid(
		getUserCacheKey(userId),
		imageTaskUserQuotaInvalidationKey(userId),
		&userCache,
	)
	if err != nil {
		return nil, err
	}
	return verifyUserBaseCache(userId, &userCache)
}

func cacheGetUserBase(userId int) (*UserBase, error) {
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var userCache UserBase
	// Try getting from Redis first
	err := common.RedisHGetObj(getUserCacheKey(userId), &userCache)
	if err != nil {
		return nil, err
	}
	return verifyUserBaseCache(userId, &userCache)
}

func ensureUserQuotaCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	var lastErr error
	for attempt := 0; attempt < quotaCachePopulateAttempts; attempt++ {
		if _, err := cacheGetUserBase(userId); err == nil {
			return nil
		}

		generation, err := userQuotaCacheGeneration(userId)
		if err != nil {
			return err
		}
		var user User
		if err := DB.Unscoped().First(&user, userId).Error; err != nil {
			return err
		}
		if user.DeletedAt.Valid {
			user.Status = common.UserStatusDisabled
		}
		if _, err := populateUserCacheAtGeneration(user, generation); err != nil {
			return err
		}
		if _, err := cacheGetUserBase(userId); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return fmt.Errorf("failed to initialize user quota cache after generation retries: %w", lastErr)
}

// Add atomic quota operations using hash fields.
// Batch mode updates live counters via guarded Lua; direct mode keeps pinned
// reconciliation ledgers in sync and invalidates unpinned snapshots.
func cacheIncrUserQuota(userId int, delta int64) error {
	if !common.RedisEnabled {
		return nil
	}
	if common.BatchUpdateEnabled {
		_, err := cacheApplyUserQuotaDelta(userId, delta)
		return err
	}
	return applyUserQuotaCacheDelta(userId, delta)
}

func cacheDecrUserQuota(userId int, delta int64) error {
	return cacheIncrUserQuota(userId, -delta)
}

// syncCreditUserQuotaCache 在授信事务（充值/兑换等）提交后同步把增量补进缓存
// 余额。预扣以缓存值为准（存在期间），授信不能绕过它，否则新到账的额度在
// 缓存过期前不可用；缓存未命中无需处理，下次读取会从已提交的数据库余额水合。
func syncCreditUserQuotaCache(userId int, quota int, operation string) {
	if quota <= 0 {
		return
	}
	if err := cacheIncrUserQuota(userId, int64(quota)); err != nil {
		common.SysLog(common.LogText("failed to sync %s credit to user quota cache: %s", operation, err.Error()))
	}
	rearmWalletQuotaReminderIfRecovered(userId)
}

// Helper functions to get individual fields if needed
func getUserGroupCache(userId int) (string, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return "", err
	}
	return cache.Group, nil
}

func getUserQuotaCache(userId int) (int, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return 0, err
	}
	return cache.Quota, nil
}

func getUserNameCache(userId int) (string, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return "", err
	}
	return cache.Username, nil
}

func getUserSettingCache(userId int) (dto.UserSetting, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return dto.UserSetting{}, err
	}
	return cache.GetSetting(), nil
}

func updateUserStatusCache(userId int, status bool) error {
	if !common.RedisEnabled {
		return nil
	}
	statusInt := common.UserStatusEnabled
	if !status {
		statusInt = common.UserStatusDisabled
	}
	cacheKey := getUserCacheKey(userId)
	var existing UserBase
	if err := common.RedisHGetObj(cacheKey, &existing); err == nil &&
		existing.Id == userId && existing.CacheSchema == userCacheSchemaVersion &&
		existing.AuthVersion > 0 && existing.CacheExpiresAt > 0 {
		existing.Status = statusInt
		if mac, macErr := existing.cacheMAC(); macErr == nil {
			return common.RDB.HSet(context.Background(), cacheKey,
				"Status", fmt.Sprintf("%d", statusInt),
				"CacheMAC", mac,
			).Err()
		}
	}
	return common.RedisHSetField(cacheKey, "Status", fmt.Sprintf("%d", statusInt))
}

// RefreshUserGroupCache publishes current user metadata after a group change.
func RefreshUserGroupCache(userId int) error {
	return PublishUserAuthCache(userId)
}

// GetUserLanguage returns the user's language preference from cache
// Uses the existing GetUserCache mechanism for efficiency
func GetUserLanguage(userId int) string {
	userCache, err := GetUserCache(userId)
	if err != nil {
		return ""
	}
	return userCache.GetSetting().Language
}
