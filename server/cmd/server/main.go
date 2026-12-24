package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/labstack/echo/v5"
	echoMiddleware "github.com/labstack/echo/v5/middleware"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/cron"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dav"
	"github.com/naiba/bonds/internal/frontend"
	"github.com/naiba/bonds/internal/handlers"
	appMiddleware "github.com/naiba/bonds/internal/middleware"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

var Version = "dev"

//	@title			Bonds API
//	@version		1.0
//	@description	Personal relationship manager RESTful API.

//	@contact.name	Bonds Team
//	@contact.url	https://github.com/naiba/bonds

//	@license.name	AGPL-3.0
//	@license.url	https://www.gnu.org/licenses/agpl-3.0.html

//	@BasePath	/api

//	@securityDefinitions.apikey	BearerAuth
//	@in							header
//	@name						Authorization
//	@description				JWT Bearer token. Format: "Bearer {token}"

func main() {
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("Invalid configuration: %v", err)
	}
	if cfg.UsesBuiltInJWTSecret() {
		// 只告警、不拒绝启动：非 production 环境一直允许用内置密钥，改成报错会让现有部署起不来；
		// 换成随机密钥则会让已有会话和已保存的 CardDAV 订阅密码全部失效。
		log.Printf("WARNING: JWT_SECRET is the built-in default, which is public. Anyone can forge login sessions for this instance. Set JWT_SECRET to a random value of at least 32 characters.")
	}

	db, err := database.Connect(&cfg.Database, cfg.Debug)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	if err := database.AutoMigrate(db); err != nil {
		log.Fatalf("Failed to run migrations: %v", err)
	}

	if err := models.SeedCurrencies(db); err != nil {
		log.Fatalf("Failed to seed currencies: %v", err)
	}

	systemSettingService := startupSystemSettingService(db, cfg)
	if err := services.SeedSettingsFromEnv(systemSettingService, cfg); err != nil {
		log.Fatalf("Failed to seed system settings: %v", err)
	}
	oauthProviderService := startupOAuthProviderService(db, cfg, systemSettingService)
	oauthProviderService.ReloadProviders()

	migrateUploadDir(cfg.Storage.UploadDir)
	legacyFileService := services.NewVaultFileService(db, cfg.Storage.UploadDir)
	if migrated, err := legacyFileService.MigrateLegacyPaths(); err != nil {
		log.Printf("WARNING: failed to migrate legacy Monica file paths: %v", err)
	} else if migrated > 0 {
		log.Printf("Migrated %d legacy Monica files to canonical storage", migrated)
	}
	services.BackfillImportantDateReminderSchedules(db)
	if err := models.BackfillTaskStatuses(db); err != nil {
		log.Printf("WARNING: failed to backfill task statuses: %v", err)
	}
	if err := models.BackfillContactImportantDateTranslationKeys(db); err != nil {
		log.Printf("WARNING: failed to backfill important date type translation keys: %v", err)
	}
	if err := models.BackfillActivityTaskPostCalendarTypes(db); err != nil {
		log.Printf("WARNING: failed to backfill activity/task/post calendar types: %v", err)
	}
	if err := models.BackfillHowWeMetQuickFactTemplates(db); err != nil {
		log.Printf("WARNING: failed to backfill how-we-met quick fact templates: %v", err)
	}
	if err := models.BackfillActivityDefaultDeletability(db); err != nil {
		log.Printf("WARNING: failed to backfill activity default deletability: %v", err)
	}
	if err := models.BackfillInteractionActivityTypes(db); err != nil {
		log.Printf("WARNING: failed to backfill interaction activity types: %v", err)
	}
	if err := models.BackfillMonicaActivityNotes(db); err != nil {
		log.Printf("WARNING: failed to migrate Monica activity notes: %v", err)
	}
	scheduler := cron.NewScheduler(db)
	scheduler.Start()
	// Sanitized operator log is bounded: it contains no private content, and
	// expires after 90 days to avoid unbounded growth and stale identifiers.
	if err := scheduler.RegisterJob("0 15 2 * * *", "expire_audit_events", func() {
		if err := db.Where("created_at < ?", time.Now().AddDate(0, 0, -90)).Delete(&models.AuditEvent{}).Error; err != nil {
			log.Printf("[cron] expire_audit_events error: %v", err)
		}
	}); err != nil {
		log.Printf("WARNING: Failed to register audit retention job: %v", err)
	}

	mailer := services.NewDynamicMailer(systemSettingService)
	notificationSender := services.NewShoutrrrSender()
	reminderScheduler := services.NewReminderSchedulerService(db, mailer, notificationSender)
	if err := scheduler.RegisterJob("0 * * * * *", "process_reminders", func() {
		reminderScheduler.ProcessDueReminders()
	}); err != nil {
		log.Printf("WARNING: Failed to register reminder cron job: %v", err)
	}

	vcardService := services.NewVCardService(db)
	davClientService := services.NewDavClientService(db, cfg.JWT.Secret)
	davSyncService := services.NewDavSyncService(db, davClientService, vcardService)
	if err := scheduler.RegisterJob("0 */5 * * * *", "sync_address_books", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if err := davSyncService.SyncAllDue(ctx); err != nil {
			log.Printf("[cron] sync_address_books error: %v", err)
		}
	}); err != nil {
		log.Printf("WARNING: Failed to register DAV sync cron job: %v", err)
	}

	backupService := services.NewBackupService(db, cfg)
	backupService.SetSystemSettings(systemSettingService)
	// reloadBackup keeps the backup cron job in sync with the backup.cron
	// system setting. It is invoked at startup and registered as a reloader so
	// that changing the schedule in the admin panel takes effect immediately.
	reloadBackup := func() {
		backupCron := systemSettingService.GetWithDefault("backup.cron", cfg.Backup.Cron)
		if err := scheduler.UpsertJob(backupCron, "create_backup", func() {
			if _, err := backupService.Create(); err != nil {
				log.Printf("WARNING: Backup cron failed: %v", err)
			}
			if err := backupService.CleanOldBackups(); err != nil {
				log.Printf("WARNING: Backup cleanup failed: %v", err)
			}
		}); err != nil {
			log.Printf("WARNING: Failed to register backup cron job: %v", err)
		}
	}
	reloadBackup()

	e := echo.New()

	if cfg.Debug {
		e.Use(appMiddleware.RequestLogger())
	}
	e.Use(echoMiddleware.Recover())
	e.Use(appMiddleware.Locale())

	davPush := handlers.RegisterRoutes(e, db, cfg, Version, reloadBackup)

	dav.SetupDAVRoutesWithPush(e, db, cfg.Storage.UploadDir, davPush, dav.WithPasswordAuthPolicy(func() bool {
		return systemSettingService.GetBool("auth.password.enabled", true)
	}))

	if frontend.HasDistFiles() {
		frontend.RegisterSPARoutes(e)
		log.Println("Serving embedded frontend")
	} else {
		log.Println("No embedded frontend found, API-only mode")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	addr := fmt.Sprintf("%s:%s", cfg.Server.Host, cfg.Server.Port)
	serverCtx, stopServer := context.WithCancel(context.Background())
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		log.Printf("Starting server on %s", addr)
		startConfig := echo.StartConfig{
			Address:         addr,
			HideBanner:      true,
			GracefulTimeout: 10 * time.Second,
		}
		if err := startConfig.Start(serverCtx, e); err != nil {
			log.Printf("Server stopped: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down...")

	cronCtx := scheduler.Stop()
	select {
	case <-cronCtx.Done():
		log.Println("Cron scheduler stopped")
	case <-time.After(30 * time.Second):
		log.Println("Cron scheduler stop timed out")
	}

	stopServer()
	<-serverDone

	log.Println("Server exited")
}

func startupSystemSettingService(db *gorm.DB, cfg *config.Config) *services.SystemSettingService {
	// Startup reads encrypted rows before route registration, so it must use SETTINGS_ENC_KEY.
	return services.NewSystemSettingServiceWithCipher(db, cfg.Security.SettingsEncKey)
}

func startupOAuthProviderService(db *gorm.DB, cfg *config.Config, systemSettingService *services.SystemSettingService) *services.OAuthProviderService {
	oauthProviderService := services.NewOAuthProviderServiceWithCipher(db, cfg.Security.SettingsEncKey)
	oauthProviderService.SetSystemSettings(systemSettingService)
	return oauthProviderService
}

func migrateModulesToContactPage(db *gorm.DB) {
	var moduleIDs []uint
	db.Raw(`SELECT id FROM modules WHERE type IN ('addresses','contact_information')`).Scan(&moduleIDs)
	if len(moduleIDs) == 0 {
		return
	}
	result := db.Exec(`
		UPDATE module_template_pages SET template_page_id = (
			SELECT tp2.id FROM template_pages tp2
			WHERE tp2.slug = 'contact'
			AND tp2.template_id = (
				SELECT tp1.template_id FROM template_pages tp1 WHERE tp1.id = module_template_pages.template_page_id
			)
			LIMIT 1
		)
		WHERE module_id IN (?)
		AND template_page_id IN (SELECT id FROM template_pages WHERE slug = 'social')
	`, moduleIDs)
	if result.RowsAffected > 0 {
		log.Printf("Migrated %d module-page bindings from 'social' to 'contact' page", result.RowsAffected)
	}
}

func migrateUploadDir(currentDir string) {
	if currentDir != "data/uploads" {
		return
	}
	oldDir := "uploads"
	if info, err := os.Stat(oldDir); err != nil || !info.IsDir() {
		return
	}
	if _, err := os.Stat(currentDir); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(currentDir), 0o755); err != nil {
		log.Printf("WARNING: failed to create parent for %s: %v", currentDir, err)
		return
	}
	if err := os.Rename(oldDir, currentDir); err != nil {
		log.Printf("WARNING: failed to migrate %s -> %s: %v", oldDir, currentDir, err)
		return
	}
	log.Printf("Migrated upload directory: %s -> %s", oldDir, currentDir)
}
