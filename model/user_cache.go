package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
)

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

func userCacheTTLSeconds() int {
	ttl := common.RedisKeyCacheSeconds()
	if ttl <= 0 {
		return 60
	}
	return ttl
}

// invalidateUserCache clears user cache
func invalidateUserCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	return common.RedisDelKey(getUserCacheKey(userId))
}

func populateUserCache(user User) error {
	if !common.RedisEnabled {
		return nil
	}
	return writeUserCache(user.ToBaseUser(), &user.WalletCreditVersion)
}

// updateUserCache refreshes non-quota user cache fields.
// Quota is maintained by atomic quota delta paths and must not be overwritten
// by stale user snapshots from profile/settings updates.
func updateUserCache(user User) error {
	if !common.RedisEnabled {
		return nil
	}
	return writeUserCache(user.ToBaseUser(), nil)
}

// GetUserCache returns fenced user metadata even if a racing wallet credit
// prevents quota hydration. In that case no spendable quota is advertised.
func GetUserCache(userId int) (*UserBase, error) {
	return getUserCache(userId, false)
}

func getUserCache(userId int, requireWallet bool) (*UserBase, error) {
	// Try getting from Redis first
	userCache, err := cacheGetUserBase(userId)
	if err == nil {
		return userCache, nil
	}

	// Redis misses and read failures both fall back to the shared database. A
	// version fence newer than the database is the one exception: allowing that
	// snapshot would re-authorize a user while a restrictive update is pending.
	for attempt := 0; ; attempt++ {
		user, err := GetUserById(userId, false)
		if err != nil {
			return nil, err
		}
		if common.RedisEnabled {
			floor, floorErr := getUserAuthVersionFloor(userId)
			if floorErr == nil && floor > user.AuthVersion {
				return nil, ErrUserAuthCachePending
			}
			if err := populateUserCache(*user); err != nil {
				// Retry the cold read if a credit committed while it was in flight.
				if errors.Is(err, errWalletSnapshotStale) {
					if attempt == 0 {
						continue
					}
					// The atomic fill checked the auth fences before the wallet
					// floor. Only the balance is unusable, not the identity.
					if requireWallet {
						return nil, err
					}
					user.Quota = 0
					return user.ToBaseUser(), nil
				}
				if errors.Is(err, ErrUserAuthCachePending) {
					return nil, err
				}
				common.SysLog(common.LogText("failed to synchronously populate user cache: %s", err.Error()))
			}
		}
		return user.ToBaseUser(), nil
	}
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
	return &userCache, nil
}

// Add atomic quota operations using hash fields.
// 通过守卫式 Lua 脚本执行：哈希不存在时直接跳过（下次读取会从数据库水合），
// 不会像裸 HINCRBY 那样创建只含 Quota 字段的残缺哈希。
func cacheIncrUserQuota(userId int, delta int64) error {
	if !common.RedisEnabled {
		return nil
	}
	_, err := cacheApplyUserQuotaDelta(userId, delta)
	return err
}

func cacheDecrUserQuota(userId int, delta int64) error {
	return cacheIncrUserQuota(userId, -delta)
}

// The hash remembers the database version that seeded its Quota, not the last
// delivered credit. This also handles two committed credits delivered in reverse.
func (credit walletCredit) syncCache() {
	if credit.version == 0 || !common.RedisEnabled {
		return
	}
	const script = `
local version = tonumber(ARGV[1])
if version > tonumber(redis.call('GET', KEYS[2]) or '0') then
  redis.call('SET', KEYS[2], ARGV[1], 'EX', ARGV[5])
end
if redis.call('HGET', KEYS[1], 'Id') == ARGV[2]
  and redis.call('HGET', KEYS[1], 'CacheSchema') == ARGV[3]
  and redis.call('HEXISTS', KEYS[1], 'Quota') == 1
  and version > tonumber(redis.call('HGET', KEYS[1], 'QuotaSnapshotVersion') or '0')
  and redis.call('SET', KEYS[3], '1', 'NX', 'EX', ARGV[5]) then
  redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[4])
end
return 1`
	key := getUserCacheKey(credit.userId)
	keys := []string{key, walletCreditFloorKey(credit.userId), fmt.Sprintf("wallet:applied:{%s}:%d", key, credit.version)}
	if err := common.RDB.Eval(context.Background(), script, keys,
		credit.version, credit.userId, userCacheSchemaVersion, credit.quota, userAuthFenceTTLSeconds()).Err(); err != nil {
		common.SysLog(common.LogText("failed to sync wallet credit to user quota cache: %s", err.Error()))
	}
}

func walletCreditFloorKey(userId int) string {
	return fmt.Sprintf("wallet:credit:{%s}", getUserCacheKey(userId))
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
	cache, err := getUserCache(userId, true)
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
