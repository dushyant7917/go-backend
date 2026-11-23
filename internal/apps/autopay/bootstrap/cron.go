package bootstrap

import (
	"context"
	"time"

	"go-backend/internal/common/cronrun"

	"gorm.io/gorm"
)

// cronTimeout bounds one cron run: far above a night's work, short enough that a hung gateway call cannot pin a
// GitHub Actions runner for hours.
const cronTimeout = 3 * time.Hour

// RunCron is the shared main of every autopay cron: through cronrun it loads the environment, initializes Sentry, opens
// the cron database connection and exits non-zero on failure; here it builds the autopay system, runs job under the
// cron timeout and flushes analytics events before returning.
func RunCron(name string, job func(ctx context.Context, a *Autopay) error) {
	cronrun.Run(name, func(db *gorm.DB, env string) error {
		a := New(db, env)
		ctx, cancel := context.WithTimeout(context.Background(), cronTimeout)
		defer cancel()

		err := job(ctx, a)
		a.Service.WaitForEvents() // flush Meta/PostHog events before exiting
		return err
	})
}
