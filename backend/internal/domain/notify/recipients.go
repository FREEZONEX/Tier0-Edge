package notify

import (
	"context"
	"strconv"

	"backend/internal/i18n"
	"backend/internal/repo"
	"gorm.io/gorm"
)

const MaxConfiguredRecipients = 100

func recipientIDs(values []string) ([]int64, error) {
	ids := make([]int64, 0, len(values))
	for _, value := range values {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
			return nil, repo.ErrInvalidArgument
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func ValidateRecipients(users, groups []string) error {
	if len(users)+len(groups) > MaxConfiguredRecipients {
		return repo.ErrInvalidArgument
	}
	if _, err := recipientIDs(users); err != nil {
		return err
	}
	_, err := recipientIDs(groups)
	return err
}

func ResolveRecipients(ctx context.Context, store *repo.NotifyMessageRepo, users, groups []string, maxUsers int, allowed func(int64) (bool, error)) ([]int64, error) {
	if len(users)+len(groups) > MaxConfiguredRecipients {
		return nil, repo.ErrInvalidArgument
	}
	ids, err := recipientIDs(users)
	if err != nil {
		return nil, err
	}
	groupIDs, err := recipientIDs(groups)
	if err != nil {
		return nil, err
	}
	// A zero maximum admits the full union of the selected groups.
	limit := -1
	if maxUsers > 0 {
		limit = maxUsers + 1
	}
	candidates, err := store.ActiveRecipientIDs(ctx, ids, groupIDs, limit)
	if err != nil {
		return nil, err
	}
	if maxUsers > 0 && len(candidates) > maxUsers {
		return nil, repo.ErrInvalidArgument
	}
	var recipients []int64
	for _, id := range candidates {
		ok, err := allowed(id)
		if err != nil {
			return nil, err
		}
		if ok {
			recipients = append(recipients, id)
		}
	}
	return recipients, nil
}

func RecipientsByLanguage(ctx context.Context, tx *gorm.DB, recipients []int64) (map[string][]int64, error) {
	preferences, err := repo.NewUserConfigRepo(tx).MainLanguages(ctx, recipients)
	if err != nil {
		return nil, err
	}
	defaultLang := i18n.ConfiguredLanguage()
	groups := make(map[string][]int64, 2)
	for _, id := range recipients {
		lang := i18n.NormalizeLanguage(preferences[id])
		if lang == "" {
			lang = defaultLang
		}
		groups[lang] = append(groups[lang], id)
	}
	return groups, nil
}
