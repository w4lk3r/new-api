package model

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// This is the released private schema, before wallet-sized ledger columns.
type legacyInvitationRewardRecord struct {
	Id          int
	InviterId   int    `gorm:"index"`
	InviteeId   int    `gorm:"index"`
	Type        string `gorm:"type:varchar(32);uniqueIndex:idx_invitation_reward_source"`
	SourceId    string `gorm:"type:varchar(255);uniqueIndex:idx_invitation_reward_source"`
	BaseQuota   int
	Rate        float64 `gorm:"type:decimal(10,6)"`
	RewardQuota int
	Status      string `gorm:"type:varchar(32);index"`
	CreatedAt   int64  `gorm:"autoCreateTime"`
	SettledAt   int64
	Remark      string `gorm:"type:varchar(255)"`
}

func (legacyInvitationRewardRecord) TableName() string { return "invitation_reward_records" }

func TestInvitationRewardDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "mysql_found_rows", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var dialector gorm.Dialector
			switch dialect {
			case "sqlite":
				dialector = sqlite.Open(filepath.Join(t.TempDir(), "rewards.db") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate")
			case "mysql", "mysql_found_rows":
				dsn := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured; MySQL validation was not run")
				}
				if dialect == "mysql_found_rows" {
					config, err := mysqldriver.ParseDSN(dsn)
					require.NoError(t, err)
					config.ClientFoundRows = true
					dsn = config.FormatDSN()
				}
				dialector = mysql.Open(dsn)
			case "postgres":
				dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured; PostgreSQL validation was not run")
				}
				dialector = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
			}
			db, err := gorm.Open(dialector, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(2)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			if dialect != "sqlite" {
				var databaseName, version string
				query := "SELECT DATABASE()"
				if dialect == "postgres" {
					query = "SELECT current_database()"
				}
				require.NoError(t, db.Raw(query).Scan(&databaseName).Error)
				require.Contains(t, strings.ToLower(databaseName), "test", "DSN must point to a dedicated test database")
				require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
				t.Logf("database=%s version=%s", databaseName, version)
			} else {
				var version string
				require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
				t.Logf("SQLite version=%s", version)
			}
			for _, scenario := range []string{"fresh", "private_schema_upgrade"} {
				t.Run(scenario, func(t *testing.T) {
					// Refuse an occupied database, even one named "test". Cleanup
					// only removes the exact tables created by this test.
					tables := []any{&Option{}, &SystemTask{}, &InvitationPayout{}, &InvitationRewardRecord{}, &TopUp{}, &Log{}, &User{}}
					for _, table := range tables {
						require.False(t, db.Migrator().HasTable(table), "test table already exists; refusing to modify it")
					}
					t.Cleanup(func() {
						for _, table := range tables {
							require.NoError(t, db.Migrator().DropTable(table))
						}
					})
					previousDB, previousLogDB := DB, LOG_DB
					previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
					previousRedis := common.RedisEnabled
					DB, LOG_DB = db, db
					common.SetDatabaseTypes(common.DatabaseType(dialector.Name()), common.DatabaseType(dialector.Name()))
					common.RedisEnabled = false
					initCol()
					t.Cleanup(func() {
						DB, LOG_DB = previousDB, previousLogDB
						common.SetDatabaseTypes(previousMainType, previousLogType)
						common.RedisEnabled = previousRedis
						initCol()
					})
					require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &Log{}, &InvitationPayout{}, &Option{}, &SystemTask{}))
					preservedUser := User{Username: "legacy-inviter", AffCode: "legacy-code", Quota: 800, AffQuota: 250, AffHistoryQuota: 500}
					require.NoError(t, db.Create(&preservedUser).Error)
					if scenario == "private_schema_upgrade" {
						require.NoError(t, db.AutoMigrate(&legacyInvitationRewardRecord{}))
						require.NoError(t, db.Create(&legacyInvitationRewardRecord{
							InviterId: preservedUser.Id, InviteeId: 9, Type: InvitationRewardTypeRecharge,
							SourceId: "preserved-trade", BaseQuota: 2500, RewardQuota: 250, Rate: 10,
							Status: InvitationRewardStatusSettled, CreatedAt: 100, SettledAt: 101, Remark: "preserve audit",
						}).Error)
					}
					for range 2 {
						require.NoError(t, migrateInvitationRewardRecord(db))
					}
					if scenario == "private_schema_upgrade" {
						var preserved InvitationRewardRecord
						require.NoError(t, db.First(&preserved, "source_id = ?", "preserved-trade").Error)
						assert.Equal(t, 2500, preserved.BaseQuota)
						assert.Equal(t, 250, preserved.RewardQuota)
						assert.Equal(t, 10.0, preserved.Rate)
						assert.Equal(t, int64(100), preserved.CreatedAt)
						assert.Equal(t, int64(101), preserved.SettledAt)
						assert.Equal(t, "preserve audit", preserved.Remark)
						preserved.Id = 0
						require.Error(t, db.Create(&preserved).Error, "the source uniqueness constraint must survive migration")
					}
					var user User
					require.NoError(t, db.First(&user, preservedUser.Id).Error)
					assert.Equal(t, 800, user.Quota)
					assert.Equal(t, 250, user.AffQuota)
					assert.Equal(t, 500, user.AffHistoryQuota)
					if dialect != "sqlite" {
						columns, err := db.Migrator().ColumnTypes(&InvitationRewardRecord{})
						require.NoError(t, err)
						for _, column := range columns {
							if column.Name() == "base_quota" || column.Name() == "reward_quota" {
								assert.True(t, is64BitIntegerType(common.DatabaseType(dialector.Name()), column.DatabaseTypeName()), column.Name())
							}
						}
					}
					for _, index := range []string{"InviterId", "InviteeId", "Status", "idx_invitation_reward_source"} {
						assert.True(t, db.Migrator().HasIndex(&InvitationRewardRecord{}, index), index)
					}
					for range 2 {
						require.NoError(t, recordSignupInvitation(preservedUser.Id, 9, 75))
					}
					require.NoError(t, db.First(&user, preservedUser.Id).Error)
					assert.Equal(t, 1, user.AffCount)
					assert.Equal(t, 325, user.AffQuota)
					assert.Equal(t, 575, user.AffHistoryQuota)
					t.Run("enable_after_remote_rate_write", func(t *testing.T) {
						configureInvitationRewardsForTest(t, 75)
						oldOptions := common.OptionMap
						common.OptionMap = make(map[string]string)
						t.Cleanup(func() { common.OptionMap = oldOptions })
						require.NoError(t, UpdateOption(inviteRewardEnabledKey, "false"))
						// Another node persists the rate; this node still has the old value.
						require.NoError(t, db.Save(&Option{Key: inviteRewardRateKey, Value: "3.125001"}).Error)
						require.NoError(t, UpdateOption(inviteRewardEnabledKey, "true"))
						assert.Equal(t, 3.125001, rechargeInvitationRewardRate())
					})
					testInvitationPaymentPaths(t)
					testInvitationFailureRecovery(t)
					t.Run("legacy_rate", func(t *testing.T) {
						configureInvitationRewardsForTest(t, 0.0000004)
						inviter := User{Username: "legacy-rate", AffCode: "legacy-rate"}
						require.NoError(t, db.Create(&inviter).Error)
						buyer := User{Username: "legacy-rate-buyer", AffCode: "rate-buyer", InviterId: inviter.Id}
						require.NoError(t, db.Create(&buyer).Error)
						order := TopUp{TradeNo: "legacy-rate", UserId: buyer.Id, Amount: 1_000_000_000, PaymentProvider: PaymentProviderCreem, Status: common.TopUpStatusPending}
						require.NoError(t, db.Create(&order).Error)
						require.NoError(t, RechargeCreem(order.TradeNo, "", "", ""))
						require.NoError(t, db.First(&inviter, inviter.Id).Error)
						assert.Equal(t, 4, inviter.AffQuota)
						records, _, err := GetInvitationRewardRecords(inviter.Id, &common.PageInfo{Page: 1, PageSize: 10})
						require.NoError(t, err)
						require.Len(t, records, 1)
						assert.Equal(t, 0.0000004, records[0].Rate)
						assert.Equal(t, 4, records[0].RewardQuota)
					})
					t.Run("cache_refill_between_commit_and_credit", testWalletCreditSnapshot)
				})
			}
		})
	}
}

func testInvitationPaymentPaths(t *testing.T) {
	configureInvitationRewardsForTest(t, 100)
	previousQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 10
	t.Cleanup(func() { common.QuotaPerUnit = previousQuotaPerUnit })
	for _, provider := range []string{PaymentProviderEpay, PaymentProviderStripe, PaymentProviderCreem, PaymentProviderWaffo, PaymentProviderWaffoPancake, "manual"} {
		t.Run(provider, func(t *testing.T) {
			inviter := User{Username: "i-" + provider, AffCode: "i-" + provider, Status: common.UserStatusEnabled}
			require.NoError(t, DB.Create(&inviter).Error)
			invitee := User{Username: "e-" + provider, AffCode: "e-" + provider, Status: common.UserStatusEnabled, InviterId: inviter.Id}
			require.NoError(t, DB.Create(&invitee).Error)
			units := common.MaxQuota + 100
			credited := units * 10
			if provider == PaymentProviderCreem || provider == "manual" {
				credited = units
			}
			topup := TopUp{UserId: invitee.Id, Amount: int64(units), Money: float64(units), TradeNo: "matrix-" + provider,
				PaymentProvider: provider, PaymentMethod: provider, Status: common.TopUpStatusPending}
			if provider == "manual" {
				topup.PaymentProvider = PaymentProviderCreem
				topup.PaymentMethod = PaymentMethodCreem
			}
			require.NoError(t, DB.Create(&topup).Error)
			var settle func() error
			switch provider {
			case PaymentProviderEpay:
				settle = func() error { _, err := RechargeEpay(topup.TradeNo, provider, ""); return err }
			case PaymentProviderStripe:
				settle = func() error { return Recharge(topup.TradeNo, "customer", "") }
			case PaymentProviderCreem:
				settle = func() error { return RechargeCreem(topup.TradeNo, "", "", "") }
			case PaymentProviderWaffo:
				settle = func() error { return RechargeWaffo(topup.TradeNo, "") }
			case PaymentProviderWaffoPancake:
				settle = func() error { return RechargeWaffoPancake(topup.TradeNo) }
			case "manual":
				settle = func() error { return ManualCompleteTopUp(topup.TradeNo, "") }
			}
			if provider == PaymentProviderEpay {
				// Two simultaneous callbacks should both be acknowledged while only one credits the order.
				start := make(chan struct{})
				results := make(chan error, 2)
				for range 2 {
					go func() { <-start; results <- settle() }()
				}
				close(start)
				first, second := <-results, <-results
				require.NoError(t, first)
				require.NoError(t, second)
			} else {
				require.NoError(t, settle())
			}
			// Regardless of duplicate callback response, money and commission stay once.
			_ = settle()
			topup.RewardInviterId = inviter.Id
			rewardRate := rechargeInvitationRewardRate()
			require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
				return settleRechargeInvitationRewardTx(tx, &topup, credited, rewardRate)
			}), "ledger uniqueness must also protect retries without the top-up status guard")
			require.NoError(t, DB.First(&invitee, invitee.Id).Error)
			require.NoError(t, DB.First(&inviter, inviter.Id).Error)
			assert.Equal(t, credited, invitee.Quota)
			assert.Equal(t, credited, inviter.AffQuota)
			assert.Equal(t, credited, inviter.AffHistoryQuota)
			var records []InvitationRewardRecord
			require.NoError(t, DB.Where("source_id = ?", topup.TradeNo).Find(&records).Error)
			require.Len(t, records, 1)
			assert.Equal(t, credited, records[0].BaseQuota)
			assert.Equal(t, credited, records[0].RewardQuota)
			assert.Equal(t, InvitationRewardStatusSettled, records[0].Status)
			_, err := ClearInvitationRewardQuota(inviter.Id, 99, common.RoleRootUser, credited-1, credited-1)
			require.ErrorIs(t, err, ErrInvitationPayoutChanged)
			cleared, err := ClearInvitationRewardQuota(inviter.Id, 99, common.RoleRootUser, credited, credited)
			require.NoError(t, err)
			assert.Equal(t, credited, cleared)
			var receipts []InvitationPayout
			require.NoError(t, DB.Where("user_id = ?", inviter.Id).Find(&receipts).Error)
			require.Len(t, receipts, 1)
			assert.Equal(t, 99, receipts[0].OperatorId)
			assert.Equal(t, credited, receipts[0].Quota)
			assert.Equal(t, credited, receipts[0].History)
			assert.Positive(t, receipts[0].CreatedAt)
			require.NoError(t, DB.First(&inviter, inviter.Id).Error)
			assert.Zero(t, inviter.AffQuota)
			assert.Equal(t, credited, inviter.AffHistoryQuota)
		})
	}
}

func testInvitationFailureRecovery(t *testing.T) {
	t.Helper()
	configureInvitationRewardsForTest(t, 10)
	inviter := User{Username: "recovery-inviter", AffCode: "recovery1", Status: common.UserStatusEnabled}
	require.NoError(t, DB.Create(&inviter).Error)
	buyer := User{Username: "recovery-buyer", AffCode: "recovery2", InviterId: inviter.Id}
	require.NoError(t, DB.Create(&buyer).Error)
	order := TopUp{TradeNo: "recovery", UserId: buyer.Id, Amount: 1000, PaymentProvider: PaymentProviderCreem, Status: common.TopUpStatusPending}
	require.NoError(t, DB.Create(&order).Error)
	failingTable := "invitation_reward_records"
	const hook = "test:invitation_write_failure"
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == failingTable {
			tx.AddError(errors.New("test write failure"))
		}
	}))
	t.Cleanup(func() { assert.NoError(t, DB.Callback().Create().Remove(hook)) })
	require.NoError(t, RechargeCreem(order.TradeNo, "", "", ""))
	require.NoError(t, DB.First(&order, order.Id).Error)
	assert.Equal(t, common.TopUpStatusSuccess, order.Status)
	assert.Equal(t, 1000, order.RewardBase)
	require.NoError(t, DB.First(&buyer, buyer.Id).Error)
	assert.Equal(t, 1000, buyer.Quota)
	failingTable = "invitation_payouts"
	processTopUpInvitationReward(order.Id)
	processTopUpInvitationReward(order.Id)
	require.NoError(t, DB.First(&inviter, inviter.Id).Error)
	assert.Equal(t, 100, inviter.AffQuota)
	_, err := ClearInvitationRewardQuota(inviter.Id, 99, common.RoleRootUser, 100, 100)
	require.Error(t, err)
	require.NoError(t, DB.First(&inviter, inviter.Id).Error)
	assert.Equal(t, 100, inviter.AffQuota)

	require.NoError(t, DB.Model(&inviter).Update("aff_history", common.MaxWalletQuota).Error)
	for range 2 {
		require.NoError(t, recordSignupInvitation(inviter.Id, buyer.Id, 10))
	}
	require.NoError(t, DB.First(&inviter, inviter.Id).Error)
	assert.Equal(t, 1, inviter.AffCount)
	assert.Equal(t, 100, inviter.AffQuota)
	var record InvitationRewardRecord
	require.NoError(t, DB.Where("inviter_id = ? AND type = ?", inviter.Id, InvitationRewardTypeSignup).First(&record).Error)
	assert.Equal(t, InvitationRewardStatusFailed, record.Status)
}

// Exercise the actual commit, cold read, and post-commit notification boundaries.
// A credit delivered late must not duplicate a credit already in the snapshot;
// a genuinely newer credit must not be lost to an out-of-order notification.
func testWalletCreditSnapshot(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	user := createReserveTestUser(t, 7)
	apply := func(amount int) walletCredit {
		var credit walletCredit
		require.NoError(t, DB.Transaction(func(tx *gorm.DB) error { return credit.apply(tx, user.Id, amount, nil) }))
		return credit
	}
	first := apply(100)
	cached, err := GetUserCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 107, cached.Quota)
	var profile User
	require.NoError(t, DB.First(&profile, user.Id).Error)
	second, third := apply(20), apply(30)
	profile.DisplayName = "edited after a credit"
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error { return profile.UpdateWithTx(tx, false) }))
	require.EqualValues(t, 3, profile.WalletCreditVersion)
	third.syncCache()
	first.syncCache()
	second.syncCache()
	third.syncCache() // Redis client can retry after losing a response.
	cached, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 157, cached.Quota)
	ok, err := TryReserveUserQuota(user.Id, 158)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, invalidateUserCache(user.Id))
	require.ErrorIs(t, populateUserCache(user), errWalletSnapshotStale)
	cached, err = GetUserCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 157, cached.Quota)

	// Pin the credit floor one version ahead, as if a credit won the race
	// after each DB read. No sleeps or scheduling assumptions are needed.
	require.NoError(t, invalidateUserCache(user.Id))
	require.NoError(t, server.Set(walletCreditFloorKey(user.Id), "4"))
	identity, err := GetUserCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, user.Id, identity.Id)
	assert.Equal(t, user.Status, identity.Status)
	assert.Zero(t, identity.Quota)
	assert.False(t, server.Exists(getUserCacheKey(user.Id)))
	_, err = GetUserQuota(user.Id, false)
	require.ErrorIs(t, err, errWalletSnapshotStale)
	ok, err = TryReserveUserQuota(user.Id, 17)
	require.ErrorIs(t, err, errWalletSnapshotStale)
	assert.False(t, ok)
	assert.Equal(t, 157, getUserQuotaFromDB(t, user.Id))

	require.NoError(t, SetUserAuthVersionFence(user.Id, user.AuthVersion+1))
	_, err = GetUserCache(user.Id)
	require.ErrorIs(t, err, ErrUserAuthCachePending)
	server.Del(getUserAuthFenceKey(user.Id))

	fourth := apply(10)
	fourth.syncCache()
	ok, err = TryReserveUserQuota(user.Id, 17)
	require.NoError(t, err)
	require.True(t, ok)
	cached, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 150, cached.Quota)
	assert.Equal(t, 150, getUserQuotaFromDB(t, user.Id))
}
