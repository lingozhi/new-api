package model

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaMutationsRemainDurableWhenRedisIsLost(t *testing.T) {
	for _, batchEnabled := range []bool{false, true} {
		name := "direct"
		if batchEnabled {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			useImageTaskTestRedis(t)

			oldSyncFrequency, oldBatchUpdateEnabled := common.SyncFrequency, common.BatchUpdateEnabled
			common.SyncFrequency = 60
			common.BatchUpdateEnabled = batchEnabled
			t.Cleanup(func() {
				common.SyncFrequency = oldSyncFrequency
				common.BatchUpdateEnabled = oldBatchUpdateEnabled
			})

			user := User{Username: "quota-cache-retry-user-" + name, Quota: 100, Status: common.UserStatusEnabled}
			require.NoError(t, DB.Create(&user).Error)
			token := Token{
				UserId:      user.Id,
				Key:         "quota-cache-retry-token-" + name,
				Name:        "quota-cache-retry-token-" + name,
				Status:      common.TokenStatusEnabled,
				RemainQuota: 100,
			}
			require.NoError(t, DB.Create(&token).Error)
			require.NoError(t, populateUserCache(user))
			require.NoError(t, cacheSetTokenIfAbsent(token))

			require.NoError(t, DecreaseUserQuota(user.Id, 30, false))
			require.NoError(t, DecreaseTokenQuota(token.Id, token.Key, 30))
			if batchEnabled {
				require.NoError(t, batchUpdate())
			}

			var storedUser User
			require.NoError(t, DB.First(&storedUser, user.Id).Error)
			assert.Equal(t, 70, storedUser.Quota)
			var storedToken Token
			require.NoError(t, DB.First(&storedToken, token.Id).Error)
			assert.Equal(t, 70, storedToken.RemainQuota)

			require.NoError(t, common.RDB.FlushDB(context.Background()).Err())

			require.NoError(t, DecreaseUserQuota(user.Id, 30, false))
			require.NoError(t, DecreaseTokenQuota(token.Id, token.Key, 30))
			if batchEnabled {
				require.NoError(t, batchUpdate())
			}

			require.NoError(t, DB.First(&storedUser, user.Id).Error)
			assert.Equal(t, 40, storedUser.Quota)
			require.NoError(t, DB.First(&storedToken, token.Id).Error)
			assert.Equal(t, 40, storedToken.RemainQuota)
		})
	}
}
