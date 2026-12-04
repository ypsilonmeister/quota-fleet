package main

import (
	"log"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/runtime"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newNotifier(cfg config.NotifierConfig, deliveriesDir string, st *store.Store, logger *log.Logger) runtime.Notifier {
	fileNotifier := runtime.NewFileNotifier(deliveriesDir, st)
	webhookURL := cfg.EffectiveWebhookURL()
	if webhookURL == "" {
		return fileNotifier
	}

	webhookNotifier := runtime.NewWebhookNotifier(runtime.WebhookNotifierOptions{
		URL:        webhookURL,
		Timeout:    cfg.EffectiveWebhookTimeout(),
		Retries:    cfg.EffectiveWebhookRetries(),
		RetriesSet: cfg.WebhookRetries != nil,
		Logger:     logger,
	})
	return runtime.NewMultiNotifier(fileNotifier, webhookNotifier)
}
