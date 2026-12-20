package email

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.icco.me/art/lib/config"
	"go.icco.me/art/lib/contacts"
	"go.icco.me/art/lib/cost"
	"go.icco.me/art/lib/gmail"
	"go.icco.me/art/lib/models"
	"go.icco.me/art/lib/oauth"
	"go.icco.me/art/lib/settings"
	gutillog "go.icco.me/gutil/logging"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// triageLockKey is the app-wide Postgres advisory-lock key for triage passes.
const triageLockKey = 0x4152545f5452 // "ART_TR"

// Runner executes an email-triage pass across all linked accounts and records
// it as an AgentRun row (kind=triage).
type Runner struct {
	Cfg   *config.Config
	DB    *gorm.DB
	OAuth *oauth.Flow
	// Settings is read once per pass, so an edit lands on the next run.
	Settings *settings.Store
}

// RunAll triages both inboxes. It returns an error only for fatal setup
// failures; per-account problems are recorded in the run summary.
func (r *Runner) RunAll(ctx context.Context) error {
	log := gutillog.FromContext(ctx)
	vals, err := r.Settings.Load(ctx)
	if err != nil {
		return err
	}
	if !vals.TriageEnabled {
		log.Infow("triage disabled, skipping")
		return nil
	}

	// Advisory locks are session-scoped, so lock and unlock need one conn.
	sqlDB, err := r.DB.DB()
	if err != nil {
		return err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", triageLockKey).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		log.Infow("triage already running, skipping")
		return nil
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", triageLockKey)
	}()

	run := models.AgentRun{
		Kind:      models.AgentRunTriage,
		StartedAt: time.Now(),
		Status:    models.AgentRunRunning,
		Model:     config.TriageModel,
	}
	if err := r.DB.WithContext(ctx).Create(&run).Error; err != nil {
		return err
	}

	counts := map[string]int{}
	var runErrs []string
	processed, tokensIn, tokensOut := r.triageAccounts(ctx, run.ID, vals, counts, &runErrs)

	wedged := triageWedged(processed, counts["errors"], counts["budget_stopped"])
	if wedged != nil {
		runErrs = append(runErrs, wedged.Error())
	}

	// Record the run before failing the job, so the failure has a summary.
	if err := r.finish(ctx, run.ID, vals.TriageDryRun, counts, runErrs, tokensIn, tokensOut); err != nil {
		return err
	}
	return triageRunError(processed, runErrs, counts["budget_stopped"], wedged)
}

// triageWedged distinguishes a quiet inbox from triage being down. Per-message
// failures are non-fatal so one bad message cannot wedge the queue, which also
// means a wholly broken classifier reports success on every pass. A spent budget
// is excluded: stopping early there is intended.
func triageWedged(processed, errs, budgetStopped int) error {
	if processed > 0 || errs == 0 || budgetStopped > 0 {
		return nil
	}
	return fmt.Errorf("%w (%d attempted)", errClassifiedNone, errs)
}

func triageRunError(processed int, runErrs []string, budgetStopped int, wedged error) error {
	if wedged != nil {
		return wedged
	}
	if processed == 0 && len(runErrs) > 0 && budgetStopped == 0 {
		return fmt.Errorf("%w: %s", errRunFailed, strings.Join(runErrs, "; "))
	}
	return nil
}

func (r *Runner) triageAccounts(ctx context.Context, runID string, vals settings.Values, counts map[string]int, runErrs *[]string) (processed, tokensIn, tokensOut int) {
	log := gutillog.FromContext(ctx)

	// Corrections come from decisions Nat has manually reversed. There is no
	// autonomous reconcile pass: detecting reversals would mean inspecting mail
	// Art has already moved out of the inbox. Art only reads inbox bodies;
	// thread labels are checked separately to protect conversations Nat sent in.
	corrections, err := buildCorrections(ctx, r.DB, vals.TriageReconcileDays, maxCorrections)
	if err != nil {
		log.Warnw("building corrections failed", "err", err)
	}

	// Triage is the only LLM caller left, so this ceiling is art's whole cost
	// control.
	guard, err := cost.NewGuard(ctx, r.DB, r.Cfg.Timezone, vals.DailyBudgetUSD)
	if err != nil {
		*runErrs = append(*runErrs, "budget: "+err.Error())
		return 0, 0, 0
	}
	if err := guard.Allow(); err != nil {
		log.Warnw("skipping triage: daily budget spent",
			"spent_usd", guard.SpentUSD(), "budget_usd", guard.BudgetUSD())
		counts["budget_stopped"]++
		return 0, 0, 0
	}

	// An account whose contacts can't be read is skipped, since archiving there
	// could hit mail from someone it would have protected. The others still run.
	known, contactErrs := collectContacts(ctx, r.fetchContacts)

	classifier, err := NewClassifier(ctx, r.Cfg, corrections, guard)
	if err != nil {
		*runErrs = append(*runErrs, "classifier: "+err.Error())
		return 0, 0, 0
	}

	triager := &Triager{
		DB:                  r.DB,
		Classifier:          classifier,
		BackfillDays:        vals.TriageBackfillDays,
		MaxPerRun:           r.Cfg.Triage.MaxPerRun,
		ConfidenceThreshold: vals.TriageConfidenceThreshold,
		DryRun:              vals.TriageDryRun,
		Contacts:            known,
	}

	// Triage new inbox mail for each linked account.
	for _, kind := range []models.AccountKind{models.AccountPersonal, models.AccountWork} {
		if err := guard.Allow(); err != nil {
			log.Warnw("skipping account: daily budget spent", "account", kind,
				"spent_usd", guard.SpentUSD(), "budget_usd", guard.BudgetUSD())
			counts["budget_stopped"]++
			break
		}
		if err, ok := contactErrs[kind]; ok {
			*runErrs = append(*runErrs, fmt.Sprintf("%s: %v", kind, err))
			continue
		}
		gm, err := gmail.NewClient(ctx, r.OAuth, kind)
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				*runErrs = append(*runErrs, fmt.Sprintf("%s: client: %v", kind, err))
			}
			continue // not linked, or failed to build
		}
		n, err := triager.RunAccount(ctx, runID, kind, gm, counts)
		if err != nil {
			*runErrs = append(*runErrs, fmt.Sprintf("%s: %v", kind, err))
		}
		processed += n
		log.Infow("triaged account", "account", kind, "processed", n, "dry_run", vals.TriageDryRun)
	}
	log.Infow("triage spend", "spent_usd", guard.SpentUSD(), "budget_usd", guard.BudgetUSD())
	return processed, classifier.TokensIn(), classifier.TokensOut()
}

// contactFetcher adds one account's saved contacts to set.
type contactFetcher func(ctx context.Context, kind models.AccountKind, set contacts.Set) error

// collectContacts unions the saved contacts of every linked account, so a
// personal contact is protected in the work inbox too. Accounts whose fetch
// fails are returned in failed; unlinked accounts are skipped.
func collectContacts(ctx context.Context, fetch contactFetcher) (contacts.Set, map[models.AccountKind]error) {
	set := contacts.Set{}
	failed := map[models.AccountKind]error{}
	for _, kind := range []models.AccountKind{models.AccountPersonal, models.AccountWork} {
		if err := fetch(ctx, kind, set); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			failed[kind] = err
		}
	}
	return set, failed
}

func (r *Runner) fetchContacts(ctx context.Context, kind models.AccountKind, set contacts.Set) error {
	c, err := contacts.NewClient(ctx, r.OAuth, kind)
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	if err := c.AddEmails(ctx, set); err != nil {
		return fmt.Errorf("contacts: %w", err)
	}
	return nil
}

// maxCorrections bounds how many recent reversals feed the classifier prompt.
const maxCorrections = 15

func (r *Runner) finish(ctx context.Context, id string, dryRun bool, counts map[string]int, runErrs []string, tokensIn, tokensOut int) error {
	summary := map[string]any{
		"dry_run": dryRun,
		"errors":  runErrs,
	}
	for cat, n := range counts {
		summary[cat] = n
	}
	body, _ := json.Marshal(summary)

	status := models.AgentRunSucceeded
	errStr := ""
	if len(runErrs) > 0 {
		status = models.AgentRunFailed
		errStr = runErrs[0]
	}
	t := time.Now()
	// Record the outcome even if ctx already timed out mid-run, so a started
	// run never stays stuck "running".
	return r.DB.WithContext(context.WithoutCancel(ctx)).Model(&models.AgentRun{}).Where("id = ?", id).Updates(map[string]any{
		"ended_at":   &t,
		"status":     string(status),
		"summary":    datatypes.JSON(body),
		"error":      errStr,
		"tokens_in":  tokensIn,
		"tokens_out": tokensOut,
	}).Error
}
