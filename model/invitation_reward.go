package model

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/go-sql-driver/mysql"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	InvitationRewardTypeSignup   = "signup"
	InvitationRewardTypeRecharge = "recharge"

	InvitationRewardStatusSettled = "settled"
	InvitationRewardStatusFailed  = "failed"
)

type InvitationRewardRecord struct {
	Id              int     `json:"id"`
	InviterId       int     `json:"inviter_id" gorm:"index"`
	InviteeId       int     `json:"invitee_id" gorm:"index"`
	Type            string  `json:"type" gorm:"type:varchar(32);uniqueIndex:idx_invitation_reward_source"`
	SourceId        string  `json:"source_id" gorm:"type:varchar(255);uniqueIndex:idx_invitation_reward_source"`
	BaseQuota       int     `json:"base_quota" gorm:"type:bigint"`
	Rate            float64 `json:"rate" gorm:"type:decimal(10,6)"`
	RateExact       float64 `json:"-"` // Optional audit override for pre-upgrade rates.
	RewardQuota     int     `json:"reward_quota" gorm:"type:bigint"`
	Status          string  `json:"status" gorm:"type:varchar(32);index"`
	CreatedAt       int64   `json:"created_at" gorm:"autoCreateTime"`
	SettledAt       int64   `json:"settled_at"`
	Remark          string  `json:"remark" gorm:"type:varchar(255)"`
	InviteeUsername string  `json:"invitee_username" gorm:"column:invitee_username;->;-:migration"`
}

// Existing SQLite tables must not go through AutoMigrate's decimal-column
// rebuild: the legacy table declaration contains decimal(10,6). SQLite
// integers already support the wallet range; add missing columns/indexes only.
func migrateInvitationRewardRecord(db *gorm.DB) error {
	migrator := db.Migrator()
	if db.Dialector.Name() != "sqlite" || !migrator.HasTable(&InvitationRewardRecord{}) {
		return db.AutoMigrate(&InvitationRewardRecord{})
	}
	for _, field := range []string{
		"InviterId", "InviteeId", "Type", "SourceId", "BaseQuota", "Rate",
		"RewardQuota", "Status", "CreatedAt", "SettledAt", "Remark", "RateExact",
	} {
		if !migrator.HasColumn(&InvitationRewardRecord{}, field) {
			if err := migrator.AddColumn(&InvitationRewardRecord{}, field); err != nil {
				return err
			}
		}
	}
	for _, field := range []string{"InviterId", "InviteeId", "Status", "idx_invitation_reward_source"} {
		if !migrator.HasIndex(&InvitationRewardRecord{}, field) {
			if err := migrator.CreateIndex(&InvitationRewardRecord{}, field); err != nil {
				return err
			}
		}
	}
	return nil
}

type InvitedUser struct {
	Id          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Status      int    `json:"status"`
	CreatedAt   int64  `json:"created_at"`
}

// UserInvitedUser is the privacy-preserving view returned to the inviting user.
// It deliberately omits the real user ID, status and exact registration time.
type UserInvitedUser struct {
	Invitee        string `json:"invitee"`
	RegisteredDate string `json:"registered_date"`
}

// UserInvitationRewardRecord is the privacy-preserving reward view returned to
// the inviting user. The raw recharge amount, rate and exact timestamp remain
// available only to administrators through InvitationRewardRecord.
type UserInvitationRewardRecord struct {
	Type        string `json:"type"`
	Invitee     string `json:"invitee"`
	RewardQuota int    `json:"reward_quota"`
	RewardDate  string `json:"reward_date"`
}

func maskInvitationUsername(username string) string {
	runes := []rune(username)
	if len(runes) == 0 {
		return "-"
	}
	if len(runes) <= 2 {
		return "***"
	}
	return string(runes[0]) + "***" + string(runes[len(runes)-1])
}

func invitationDate(timestamp int64) string {
	if timestamp <= 0 {
		return "-"
	}
	return time.Unix(timestamp, 0).UTC().Format("2006-01-02")
}

// insertOnce returns true only when this transaction created the ledger entry.
func (record *InvitationRewardRecord) insertOnce(tx *gorm.DB) (bool, error) {
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		// Under clientFoundRows, MySQL reports one affected row even for a
		// no-op duplicate-key update. A plain insert distinguishes a duplicate.
		err := tx.Create(record).Error
		var duplicate *mysql.MySQLError
		if errors.As(err, &duplicate) && duplicate.Number == 1062 {
			return false, nil
		}
		return err == nil, err
	}
	result := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "type"}, {Name: "source_id"}}, DoNothing: true}).Create(record)
	return result.RowsAffected == 1, result.Error
}

func recordSignupInvitation(inviterId int, inviteeId int, rewardQuota int) error {
	if inviterId == 0 || inviteeId == 0 || inviterId == inviteeId || rewardQuota < 0 {
		return nil
	}

	sourceId := strconv.Itoa(inviteeId)
	credited := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var inviter User
		if err := lockForUpdate(tx).First(&inviter, inviterId).Error; err != nil {
			return err
		}
		if inviter.Status != common.UserStatusEnabled {
			return nil
		}

		now := common.GetTimestamp()
		record := InvitationRewardRecord{
			InviterId:   inviterId,
			InviteeId:   inviteeId,
			Type:        InvitationRewardTypeSignup,
			SourceId:    sourceId,
			RewardQuota: rewardQuota,
			Status:      InvitationRewardStatusSettled,
			SettledAt:   now,
		}
		if rewardQuota > common.MaxWalletQuota || inviter.AffQuota > common.MaxWalletQuota-rewardQuota ||
			inviter.AffHistoryQuota > common.MaxWalletQuota-rewardQuota {
			record.Status = InvitationRewardStatusFailed
			record.SettledAt = 0
			record.Remark = "invitation reward quota exceeds storage limit"
		}
		created, err := record.insertOnce(tx)
		if err != nil || !created {
			return err
		}
		if record.Status == InvitationRewardStatusFailed {
			return tx.Model(&inviter).Update("aff_count", gorm.Expr("aff_count + 1")).Error
		}

		credited = rewardQuota > 0
		return tx.Model(&inviter).Updates(map[string]any{
			"aff_count":   gorm.Expr("aff_count + 1"),
			"aff_quota":   gorm.Expr("aff_quota + ?", rewardQuota),
			"aff_history": gorm.Expr("aff_history + ?", rewardQuota),
		}).Error
	})
	if err == nil && credited {
		RecordLog(inviterId, LogTypeSystem, common.NewMessage("Bonus for inviting a user {{quota}}", map[string]any{"quota": logger.FormatQuota(rewardQuota)}))
	}
	return err
}

// Read the effective rate before opening the top-up transaction. Waiting for
// the option lock while holding a DB connection can deadlock pricing refresh.
func rechargeInvitationRewardRate() float64 {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	payment := operation_setting.GetPaymentSetting()
	if !payment.InviteRechargeRewardEnabled || !operation_setting.IsPaymentComplianceConfirmed() {
		return 0
	}
	return payment.InviteRechargeRewardRate
}

// Persist work with the buyer's credit, without touching the inviter or ledger.
func (order *TopUp) queueInvitationReward(tx *gorm.DB, base int, rate float64) error {
	if rate <= 0 || rate > 100 || math.IsNaN(rate) {
		return nil
	}
	micros := int(math.Round(rate * 1e6))

	var buyer User
	if err := tx.Select("inviter_id").First(&buyer, order.UserId).Error; err != nil {
		return err
	}
	if buyer.InviterId == 0 || buyer.InviterId == order.UserId {
		return nil
	}
	order.RewardBase, order.RewardRateMicros, order.RewardInviterId = base, micros, buyer.InviterId
	if float64(micros)/1e6 != rate {
		order.RewardRateExact = rate
	}
	return tx.Model(order).Select("RewardBase", "RewardRateMicros", "RewardInviterId", "RewardRateExact").Updates(order).Error
}

// Award and acknowledge in the same transaction; errors leave the order pending.
func processTopUpInvitationReward(id int) {
	err := DB.Transaction(func(tx *gorm.DB) error {
		var order TopUp
		err := lockForUpdate(tx).Where("reward_base > 0").First(&order, id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		rate := order.RewardRateExact
		if rate == 0 {
			rate = float64(order.RewardRateMicros) / 1e6
		}
		if err := settleRechargeInvitationRewardTx(tx, &order, order.RewardBase, rate); err != nil {
			return err
		}
		return tx.Model(&order).Update("reward_base", 0).Error
	})
	if err != nil {
		common.SysError(fmt.Sprintf("invitation reward pending for top-up %d: %v", id, err))
	}
}

// Retry transient failures and pick up committed orders after a process restart.
// Walk by ID so an unprocessable older order cannot starve later ones.
func RetryPendingInvitationRewards() {
	for {
		var after int
		for {
			var ids []int
			if err := DB.Model(&TopUp{}).Where("reward_base > 0 AND id > ?", after).Order("id").Limit(100).Pluck("id", &ids).Error; err != nil {
				common.SysError(fmt.Sprintf("list pending invitation rewards: %v", err))
				break
			}
			for _, id := range ids {
				processTopUpInvitationReward(id)
			}
			if len(ids) < 100 {
				break
			}
			after = ids[len(ids)-1]
		}
		time.Sleep(time.Minute)
	}
}

func settleRechargeInvitationRewardTx(tx *gorm.DB, topUp *TopUp, creditedQuota int, rate float64) error {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > 100 || creditedQuota <= 0 {
		return nil
	}
	if creditedQuota > common.MaxWalletQuota {
		return ErrInvalidTopUpQuota
	}

	var inviter User
	if err := lockForUpdate(tx).First(&inviter, topUp.RewardInviterId).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if inviter.Status != common.UserStatusEnabled {
		return nil
	}

	rewardDecimal := decimal.NewFromInt(int64(creditedQuota)).
		Mul(decimal.NewFromFloat(rate)).
		Div(decimal.NewFromInt(100))
	rewardQuota, err := common.WalletQuotaFromDecimalStrict(rewardDecimal)
	if err != nil {
		return err
	}
	if rewardQuota <= 0 {
		return nil
	}

	now := common.GetTimestamp()
	record := InvitationRewardRecord{
		InviterId:   inviter.Id,
		InviteeId:   topUp.UserId,
		Type:        InvitationRewardTypeRecharge,
		SourceId:    topUp.TradeNo,
		BaseQuota:   creditedQuota,
		CreatedAt:   topUp.CompleteTime,
		Rate:        rate,
		RateExact:   topUp.RewardRateExact,
		RewardQuota: rewardQuota,
		Status:      InvitationRewardStatusSettled,
		SettledAt:   now,
	}
	if inviter.AffQuota > common.MaxWalletQuota-rewardQuota ||
		inviter.AffHistoryQuota > common.MaxWalletQuota-rewardQuota {
		record.Status = InvitationRewardStatusFailed
		record.SettledAt = 0
		record.Remark = "invitation reward quota exceeds storage limit"
	}
	created, err := record.insertOnce(tx)
	if err != nil || !created {
		return err
	}
	if record.Status == InvitationRewardStatusFailed {
		return nil
	}

	return tx.Model(&inviter).Updates(map[string]any{
		"aff_quota":   gorm.Expr("aff_quota + ?", rewardQuota),
		"aff_history": gorm.Expr("aff_history + ?", rewardQuota),
	}).Error
}

func GetInvitedUsers(inviterId int, pageInfo *common.PageInfo) ([]*InvitedUser, int64, error) {
	query := DB.Model(&User{}).Where("inviter_id = ?", inviterId)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var users []*InvitedUser
	if err := query.Select("id", "username", "display_name", "status", "created_at").
		Order("id desc").
		Limit(pageInfo.GetPageSize()).
		Offset(pageInfo.GetStartIdx()).
		Scan(&users).Error; err != nil {
		return nil, 0, err
	}
	return users, total, nil
}

func GetInvitationRewardRecords(inviterId int, pageInfo *common.PageInfo) ([]*InvitationRewardRecord, int64, error) {
	query := DB.Model(&InvitationRewardRecord{}).Where("invitation_reward_records.inviter_id = ?", inviterId)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var records []*InvitationRewardRecord
	if err := query.
		Select("invitation_reward_records.*, users.username AS invitee_username").
		Joins("LEFT JOIN users ON users.id = invitation_reward_records.invitee_id").
		Order("invitation_reward_records.id desc").
		Limit(pageInfo.GetPageSize()).
		Offset(pageInfo.GetStartIdx()).
		Scan(&records).Error; err != nil {
		return nil, 0, err
	}
	for _, record := range records {
		if record.RateExact != 0 {
			record.Rate = record.RateExact
		}
	}
	return records, total, nil
}

func GetUserInvitedUsers(inviterId int, pageInfo *common.PageInfo) ([]*UserInvitedUser, int64, error) {
	query := DB.Model(&User{}).Where("inviter_id = ?", inviterId)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var rows []struct {
		Username  string
		CreatedAt int64
	}
	if err := query.Select("username", "created_at").Order("id desc").
		Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}

	users := make([]*UserInvitedUser, 0, len(rows))
	for _, row := range rows {
		users = append(users, &UserInvitedUser{
			Invitee:        maskInvitationUsername(row.Username),
			RegisteredDate: invitationDate(row.CreatedAt),
		})
	}
	return users, total, nil
}

func GetUserInvitationRewardRecords(inviterId int, pageInfo *common.PageInfo) ([]*UserInvitationRewardRecord, int64, error) {
	query := DB.Model(&InvitationRewardRecord{}).
		Where("invitation_reward_records.inviter_id = ? AND invitation_reward_records.status = ?", inviterId, InvitationRewardStatusSettled)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var rows []struct {
		Type            string
		InviteeUsername string
		RewardQuota     int
		CreatedAt       int64
	}
	if err := query.Select("invitation_reward_records.type, users.username AS invitee_username, invitation_reward_records.reward_quota, invitation_reward_records.created_at").
		Joins("LEFT JOIN users ON users.id = invitation_reward_records.invitee_id").
		Order("invitation_reward_records.id desc").
		Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}

	records := make([]*UserInvitationRewardRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, &UserInvitationRewardRecord{
			Type:        row.Type,
			Invitee:     maskInvitationUsername(row.InviteeUsername),
			RewardQuota: row.RewardQuota,
			RewardDate:  invitationDate(row.CreatedAt),
		})
	}
	return records, total, nil
}

var ErrInvitationPayoutChanged = common.NewMessage("Pending rewards changed. Reconcile the payment before clearing.")

type InvitationPayout struct {
	Id         int
	UserId     int `gorm:"index"`
	OperatorId int
	Quota      int   `gorm:"type:bigint"`
	History    int   `gorm:"type:bigint"`
	CreatedAt  int64 `gorm:"autoCreateTime"`
}

func ClearInvitationRewardQuota(userId, operatorId, operatorRole, expectedQuota, expectedHistory int) (int, error) {
	clearedQuota := 0
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).First(&user, userId).Error; err != nil {
			return err
		}
		if operatorRole != common.RoleRootUser && operatorRole <= user.Role {
			return ErrUserQuotaPermission
		}
		// History also detects an intervening transfer followed by an equal reward.
		if expectedQuota <= 0 || user.AffQuota != expectedQuota || user.AffHistoryQuota != expectedHistory {
			return ErrInvitationPayoutChanged
		}
		clearedQuota = user.AffQuota
		if err := tx.Create(&InvitationPayout{UserId: userId, OperatorId: operatorId, Quota: clearedQuota, History: expectedHistory}).Error; err != nil {
			return err
		}
		return tx.Model(&user).Update("aff_quota", 0).Error
	})
	if err != nil {
		return 0, err
	}
	return clearedQuota, nil
}
