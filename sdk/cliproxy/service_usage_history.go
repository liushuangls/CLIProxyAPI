package cliproxy

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

func (s *Service) startUsageHistory(cfg *config.Config) error {
	if cfg.UsageHistory.Disabled {
		return nil
	}
	if err := cfg.UsageHistory.Validate(); err != nil {
		return err
	}
	path := strings.TrimSpace(cfg.UsageHistory.Path)
	if path == "" {
		path = filepath.Join(cfg.AuthDir, "usage-history.db")
	}
	store, err := usagehistory.Open(path, cfg.UsageHistory.RetentionDays)
	if err != nil {
		return fmt.Errorf("start credential usage history: %w", err)
	}
	s.usageHistory = store
	s.usageMgr().RegisterNamed("credential-usage-history", store)
	s.serverOptions = append(s.serverOptions, api.WithUsageHistory(store))
	return nil
}

// stopUsageHistory follows stopAndDrainUsage. Respect its deadline, but never
// close the database while the dispatcher can still deliver accepted records.
func (s *Service) stopUsageHistory(ctx context.Context) error {
	store := s.usageHistory
	if store == nil {
		return nil
	}
	done := s.usageMgr().Done()
	select {
	case <-done:
		return store.Close()
	default:
		go func() {
			<-done
			if errClose := store.Close(); errClose != nil {
				log.WithError(errClose).Error("close usage history")
			}
		}()
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("drain usage history: %w", err)
		}
		return fmt.Errorf("usage queue did not drain before the shutdown deadline")
	}
}
