package model

import (
	"errors"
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
		"RewardQuota", "Status", "CreatedAt", "SettledAt", "Remark",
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
	if rewardQuota > common.MaxWalletQuota {
		return errors.New("invitation reward quota exceeds storage limit")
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
		created, err := record.insertOnce(tx)
		if err != nil || !created {
			return err
		}
		if inviter.AffQuota > common.MaxWalletQuota-rewardQuota ||
			inviter.AffHistoryQuota > common.MaxWalletQuota-rewardQuota {
			return errors.New("invitation reward quota exceeds storage limit")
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

func settleRechargeInvitationRewardTx(tx *gorm.DB, topUp *TopUp, creditedQuota int) error {
	paymentSetting := operation_setting.GetPaymentSetting()
	rate := paymentSetting.InviteRechargeRewardRate
	if !paymentSetting.InviteRechargeRewardEnabled ||
		!operation_setting.IsPaymentComplianceConfirmed() ||
		math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > 100 || creditedQuota <= 0 {
		return nil
	}
	if creditedQuota > common.MaxWalletQuota {
		return ErrInvalidTopUpQuota
	}

	var invitee User
	if err := tx.Select("id", "inviter_id").First(&invitee, topUp.UserId).Error; err != nil {
		return err
	}
	if invitee.InviterId == 0 || invitee.InviterId == invitee.Id {
		return nil
	}

	var inviter User
	if err := lockForUpdate(tx).First(&inviter, invitee.InviterId).Error; err != nil {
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
		InviteeId:   invitee.Id,
		Type:        InvitationRewardTypeRecharge,
		SourceId:    topUp.TradeNo,
		BaseQuota:   creditedQuota,
		Rate:        rate,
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

func ClearInvitationRewardQuota(userId, operatorRole int) (int, error) {
	clearedQuota := 0
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).First(&user, userId).Error; err != nil {
			return err
		}
		if operatorRole != common.RoleRootUser && operatorRole <= user.Role {
			return ErrUserQuotaPermission
		}
		clearedQuota = user.AffQuota
		if clearedQuota == 0 {
			return nil
		}
		return tx.Model(&user).Update("aff_quota", 0).Error
	})
	return clearedQuota, err
}
