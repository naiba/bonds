package services

import (
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
	userTimezone "github.com/naiba/bonds/internal/timezone"
	"gorm.io/gorm"
)

// These fixtures exercise calendar and address book operations after sign-up.
// Seed a separate owner and the real account defaults in each database without
// hashing a password or issuing a token for every protocol permutation.
func createCalendarTestOwner(t *testing.T, db *gorm.DB, email string) models.User {
	t.Helper()
	var account models.Account
	owner := models.User{
		FirstName: new("Test"), LastName: new("User"), Email: email, Locale: "en",
		Timezone: new(userTimezone.Default), EmailVerifiedAt: new(time.Now()),
		IsAccountAdministrator: true, IsInstanceAdministrator: true,
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&account).Error; err != nil {
			return err
		}
		owner.AccountID = account.ID
		if err := tx.Create(&owner).Error; err != nil {
			return err
		}
		if err := tx.Create(&models.AccountMembership{AccountID: account.ID, UserID: owner.ID, IsAdmin: true}).Error; err != nil {
			return err
		}
		return models.SeedAccountDefaults(tx, account.ID, owner.ID, email, owner.Locale)
	}); err != nil {
		t.Fatal(err)
	}
	return owner
}
