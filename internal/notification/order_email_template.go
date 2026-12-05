package notification

import (
	"context"
	"strings"
)

const OrderEmailTemplateKey = "order-confirmation"
const OrderEmailPreviewID = "00000000-0000-4000-8000-000000000001"

func ValidOrderEmailTemplate(tenantID, subject, body string) bool {
	if strings.TrimSpace(subject) == "" || strings.TrimSpace(body) == "" ||
		len(body) > 8000 || strings.ContainsAny(subject+body, "\x00") {
		return false
	}
	template := Template{TenantID: tenantID, Country: "IN", Key: OrderEmailTemplateKey, Version: 1,
		Locale: "en", Channel: ChannelEmail, Subject: subject, Body: body, Variables: []string{"order_id"}}
	if !validTemplate(template) {
		return false
	}
	_, _, err := render(template, map[string]string{"order_id": OrderEmailPreviewID})
	return err == nil
}

func (repository *PostgresRepository) OrderEmailTemplateVersion(ctx context.Context, tenantID string, fallback int64) (int64, error) {
	var version int64
	err := repository.pool.QueryRow(ctx, `
        SELECT COALESCE(max(version),$2) FROM notification.order_email_publications WHERE tenant_id=$1`,
		tenantID, fallback).Scan(&version)
	return version, err
}

func (*MemoryRepository) OrderEmailTemplateVersion(_ context.Context, _ string, fallback int64) (int64, error) {
	return fallback, nil
}
