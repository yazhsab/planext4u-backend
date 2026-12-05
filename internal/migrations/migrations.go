package migrations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

var serviceOrder = []string{"platform", "bankverification", "audit", "catalog", "commerce", "inventory", "payment", "ordering", "booking", "supply", "food", "fulfillment", "social", "governance", "local_verticals", "emergency", "wallet", "support", "configuration", "admin", "customer_web", "identity", "media", "messaging", "notification"}

type Migration struct {
	Service  string
	Version  int64
	Name     string
	Up       string
	Down     string
	Checksum string
}

func Discover(root string) ([]Migration, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read migration root: %w", err)
	}
	var result []Migration
	namePattern := regexp.MustCompile(`^([0-9]{6})_([a-z0-9_]+)\.up\.sql$`)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		service := entry.Name()
		files, err := os.ReadDir(filepath.Join(root, service))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			match := namePattern.FindStringSubmatch(file.Name())
			if len(match) == 0 {
				continue
			}
			version, _ := strconv.ParseInt(match[1], 10, 64)
			upPath := filepath.Join(root, service, file.Name())
			downPath := filepath.Join(root, service, strings.TrimSuffix(file.Name(), ".up.sql")+".down.sql")
			up, readErr := os.ReadFile(upPath)
			if readErr != nil {
				return nil, readErr
			}
			down, readErr := os.ReadFile(downPath)
			if readErr != nil {
				return nil, fmt.Errorf("migration %s is missing its down pair: %w", upPath, readErr)
			}
			digest := sha256.Sum256(up)
			result = append(result, Migration{Service: service, Version: version, Name: match[2], Up: string(up), Down: string(down), Checksum: hex.EncodeToString(digest[:])})
		}
	}
	sortMigrations(result, false)
	return result, nil
}

func Validate(migrations []Migration) error {
	if len(migrations) == 0 {
		return errors.New("no migrations discovered")
	}
	services := map[string][]Migration{}
	for _, migration := range migrations {
		if !contains(serviceOrder, migration.Service) || migration.Version < 1 || strings.TrimSpace(migration.Up) == "" || strings.TrimSpace(migration.Down) == "" {
			return fmt.Errorf("invalid migration %s/%06d", migration.Service, migration.Version)
		}
		services[migration.Service] = append(services[migration.Service], migration)
		if migration.Service != "platform" {
			if err := validateOwnership(migration); err != nil {
				return err
			}
		}
		if regexp.MustCompile(`(?i)(postgres(?:ql)?://|\bpassword\s*=|\bsecret\s*=)`).MatchString(migration.Up) {
			return fmt.Errorf("migration %s/%06d contains credential material", migration.Service, migration.Version)
		}
		if migration.Version > 1 && regexp.MustCompile(`(?is)\b(DROP\s+(TABLE|COLUMN)|ALTER\s+TABLE.+RENAME|ALTER\s+TABLE.+SET\s+NOT\s+NULL)\b`).MatchString(migration.Up) {
			return fmt.Errorf("migration %s/%06d contains a backward-incompatible upgrade", migration.Service, migration.Version)
		}
	}
	for _, service := range serviceOrder {
		items := services[service]
		if len(items) == 0 {
			return fmt.Errorf("service %s has no migration", service)
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Version < items[j].Version })
		for index, migration := range items {
			if migration.Version != int64(index+1) {
				return fmt.Errorf("service %s migration versions are not contiguous from one", service)
			}
		}
	}
	return nil
}

func validateOwnership(migration Migration) error {
	for _, role := range regexp.MustCompile(`(?i)\bSET\s+(?:(?:LOCAL|SESSION)\s+)?ROLE\s+"?([a-z_][a-z_0-9]*)"?`).FindAllStringSubmatch(migration.Up, -1) {
		if !strings.EqualFold(role[1], "planext4u_"+migration.Service+"_owner") {
			return fmt.Errorf("migration %s/%06d switches outside its owning role", migration.Service, migration.Version)
		}
	}
	if regexp.MustCompile(`(?i)\bSET\s+SESSION\s+AUTHORIZATION\b`).MatchString(migration.Up) {
		return fmt.Errorf("migration %s/%06d switches session authorization", migration.Service, migration.Version)
	}
	allSchemas := []string{"bankverification", "identity", "configuration", "admin", "customer_web", "catalog", "commerce", "inventory", "payment", "ordering", "booking", "supply", "food", "fulfillment", "social", "governance", "local_verticals", "emergency", "wallet", "support", "media", "audit", "messaging", "notification"}
	for _, schema := range allSchemas {
		if schema != migration.Service && regexp.MustCompile(`(?i)\b"?`+regexp.QuoteMeta(schema)+`"?\s*\.`).MatchString(migration.Up) {
			if err := validateReadContract(migration, schema); err != nil {
				return err
			}
		}
	}
	if migration.Version == 1 {
		required := []string{"AUTHORIZATION planext4u_" + migration.Service + "_owner", "REVOKE ALL ON SCHEMA " + migration.Service + " FROM PUBLIC", "GRANT USAGE ON SCHEMA " + migration.Service + " TO planext4u_" + migration.Service + "_runtime"}
		for _, marker := range required {
			if !strings.Contains(migration.Up, marker) {
				return fmt.Errorf("migration %s/%06d is missing ownership control %q", migration.Service, migration.Version, marker)
			}
		}
	}
	return nil
}

// Cross-owner SQL is denied unless a particular migration consumes an audited
// read projection/function. Source owners grant these reads in their own SQL;
// this exception never authorizes a foreign mutation, grant or role switch.
func validateReadContract(m Migration, schema string) error {
	denied := func() error {
		return fmt.Errorf("migration %s/%06d writes outside its owned schema via %s", m.Service, m.Version, schema)
	}
	code := m.Up
	var allowed map[string]bool
	switch {
	case m.Service == "media" && m.Version == 25 && m.Name == "bound_photo_restore_recovery":
		allowed = map[string]bool{
			"admin.bound_delivery_photo_restore_recovery_approved": true,
			"configuration.scoped_account_erasure_retention_days":  true,
			"identity.scoped_account_erasure_subject_effective":    true,
			"fulfillment.lock_unused_delivery_photo_source":        true,
			"ordering.lock_unused_delivery_photo_retained_at":      true,
			"commerce.lock_unused_delivery_photo_retained_at":      true,
		}
	case m.Service == "notification" && m.Version == 12 && m.Name == "segmented_push_broadcasts":
		allowed = map[string]bool{"admin.approved_segmented_push": true, "configuration.segmented_push_audience": true}
	case m.Service == "identity" && m.Version == 27 && m.Name == "notification_marketing_consent":
		allowed = map[string]bool{"configuration.notification_marketing_policy": true}
	case m.Service == "admin" && m.Version == 16 && m.Name == "order_email_template_approval":
		// This exact text literal is an operation action, never a schema reference.
		code = strings.ReplaceAll(code, `'SUPPORT.PUBLISH_ORDER_EMAIL_TEMPLATE'`, `'order-email-publication-action'`)
	case m.Service == "notification" && m.Version == 11 && m.Name == "order_email_template_publication":
		allowed = map[string]bool{"admin.approved_order_email_template": true}
	case m.Service == "admin" && m.Version == 15 && m.Name == "bound_photo_restore_recovery_approval":
		allowed = map[string]bool{"configuration.bound_photo_erasure_admins_current": true}
	case m.Service == "media" && m.Version == 24 && m.Name == "bound_delivery_photo_restore":
		allowed = map[string]bool{
			"fulfillment.lock_unused_delivery_photo_source":   true,
			"ordering.lock_unused_delivery_photo_retained_at": true,
			"commerce.lock_unused_delivery_photo_retained_at": true,
		}
	case m.Service == "media" && m.Version == 23 && m.Name == "bound_delivery_photo_erasure":
		allowed = map[string]bool{
			"admin.bound_delivery_photo_erasure_approved":         true,
			"configuration.scoped_account_erasure_retention_days": true,
			"identity.scoped_account_erasure_subject_effective":   true,
			"fulfillment.lock_unused_delivery_photo_source":       true,
			"ordering.lock_unused_delivery_photo_retained_at":     true,
			"commerce.lock_unused_delivery_photo_retained_at":     true,
		}
	case m.Service == "admin" && m.Version == 13 && m.Name == "bound_delivery_photo_erasure_approval":
		allowed = map[string]bool{"configuration.bound_photo_erasure_admins_current": true}
	case m.Service == "media" && m.Version == 21 && m.Name == "unused_delivery_photo_tombstones":
		allowed = map[string]bool{
			"fulfillment.private_delivery_signature_write_fence_installed": true,
			"ordering.unused_delivery_photo_fences_ready":                  true,
			"commerce.unused_delivery_photo_fences_ready":                  true,
			"admin.unused_delivery_photo_tombstone_approved":               true,
			"configuration.scoped_account_erasure_retention_days":          true,
			"identity.scoped_account_erasure_subject_effective":            true,
			"fulfillment.lock_unused_delivery_photo_source":                true,
			"ordering.lock_unused_delivery_photo_retained_at":              true,
			"commerce.lock_unused_delivery_photo_retained_at":              true,
		}
	case m.Service == "commerce" && m.Version == 31 && m.Name == "unused_delivery_photo_tombstone_reference",
		m.Service == "ordering" && m.Version == 33 && m.Name == "unused_delivery_photo_tombstone_reference":
		allowed = map[string]bool{"media.untombstoned_delivery_photo_reference": true}
	case m.Service == "commerce" && m.Version == 28 && m.Name == "carrier_retained_funding":
		allowed = map[string]bool{
			"ordering.carrier_retained_refund_terms":           true,
			"wallet.verify_carrier_retained_points_debit":      true,
			"wallet.verify_carrier_retained_cash_debit":        true,
			"payment.verify_carrier_retained_checkout_payment": true,
		}
	case m.Service == "wallet" && m.Version == 17 && m.Name == "carrier_retained_funding":
		allowed = map[string]bool{"payment.cash_wallet_funding_facts": true, "payment.hosted_initialization_authority": true}
	case m.Service == "ordering" && m.Version == 30 && m.Name == "carrier_retained_funding":
		allowed = map[string]bool{
			"commerce.verify_carrier_checkout_retained_funding":  true,
			"commerce.carrier_retained_funding_ready":            true,
			"commerce.verify_carrier_checkout_funding":           true,
			"commerce.carrier_checkout_funding_ready":            true,
			"admin.current_carrier_consignment_decision":         true,
			"supply.lock_approved_carrier_vendor":                true,
			"fulfillment.carrier_product_generation_active":      true,
			"fulfillment.read_verified_carrier_product_delivery": true,
			"fulfillment.read_vendor_carrier_binding":            true,
			"fulfillment.carrier_retained_funding_installed":     true,
		}
	case m.Service == "fulfillment" && m.Version == 41 && m.Name == "carrier_retained_funding":
		allowed = map[string]bool{
			"ordering.lock_verified_carrier_binding_source":  true,
			"ordering.verify_carrier_product_funding":        true,
			"payment.verify_carrier_prepaid_product_capture": true,
			"ordering.verify_carrier_shipment_funding":       true,
			"ordering.carrier_checkout_funding_ready":        true,
			"ordering.carrier_retained_ack_used":             true,
		}
	case m.Service == "commerce" && m.Version == 27 && m.Name == "carrier_checkout_funding":
		allowed = map[string]bool{
			"payment.verify_carrier_checkout_payment":                true,
			"wallet.verify_carrier_catalog_cash_debit":               true,
			"wallet.carrier_catalog_cash_debit_ready":                true,
			"wallet.saved_address_checkout_points_debit_fingerprint": true,
		}
	case m.Service == "wallet" && m.Version == 16 && m.Name == "carrier_catalog_cash_debit":
		allowed = map[string]bool{"payment.cash_wallet_funding_facts": true, "payment.hosted_initialization_authority": true}
	case m.Service == "ordering" && m.Version == 29 && m.Name == "carrier_checkout_funding":
		allowed = map[string]bool{
			"commerce.verify_carrier_checkout_funding":           true,
			"commerce.carrier_checkout_funding_ready":            true,
			"payment.verify_carrier_prepaid_product_capture":     true,
			"admin.current_carrier_consignment_decision":         true,
			"supply.lock_approved_carrier_vendor":                true,
			"fulfillment.carrier_product_generation_active":      true,
			"fulfillment.read_verified_carrier_product_delivery": true,
			"fulfillment.read_vendor_carrier_binding":            true,
		}
	case m.Service == "fulfillment" && m.Version == 40 && m.Name == "carrier_checkout_funding":
		allowed = map[string]bool{
			"ordering.lock_verified_carrier_binding_source":  true,
			"ordering.verify_carrier_product_funding":        true,
			"ordering.carrier_checkout_funding_ready":        true,
			"payment.verify_carrier_prepaid_product_capture": true,
		}
	case m.Service == "supply" && m.Version == 14 && m.Name == "carrier_vendor_enrollment_lock":
		allowed = map[string]bool{"identity.carrier_vendor_activity_allowed": true}
	case m.Service == "ordering" && m.Version == 28 && m.Name == "vendor_carrier_handoff":
		allowed = map[string]bool{
			"supply.lock_approved_carrier_vendor":            true,
			"fulfillment.carrier_product_generation_active":  true,
			"fulfillment.read_vendor_carrier_binding":        true,
			"payment.verify_carrier_prepaid_product_capture": true,
		}
	case m.Service == "ordering" && m.Version == 27 && m.Name == "issue_governed_carrier_consignment":
		allowed = map[string]bool{
			"admin.current_carrier_consignment_decision":     true,
			"supply.lock_approved_carrier_vendor":            true,
			"payment.verify_carrier_prepaid_product_capture": true,
		}
	case m.Service == "ordering" && m.Version == 26 && m.Name == "verified_carrier_consignment_observations":
		allowed = map[string]bool{"fulfillment.carrier_product_generation_active": true}
	case m.Service == "ordering" && m.Version == 23 && m.Name == "carrier_delivery_recovery_page":
		allowed = map[string]bool{"fulfillment.carrier_delivery_recovery_candidates": true}
	case m.Service == "ordering" && m.Version == 22 && m.Name == "carrier_delivery_acknowledgment":
		allowed = map[string]bool{
			"fulfillment.carrier_product_generation_active":      true,
			"fulfillment.read_verified_carrier_product_delivery": true,
			"payment.verify_carrier_prepaid_product_capture":     true,
		}
	case m.Service == "fulfillment" && m.Version == 34 && m.Name == "authorized_carrier_product_binding":
		allowed = map[string]bool{
			"ordering.lock_verified_carrier_binding_source":  true,
			"payment.verify_carrier_prepaid_product_capture": true,
		}
	case m.Service == "social" && m.Version == 11 && m.Name == "verified_telemetry_creator_rewards":
		allowed = map[string]bool{
			"identity.telemetry_subject_authority": true, "identity.telemetry_event_authorized": true,
			"identity.participant_is_operational": true, "media.sealed_social_asset_authority": true,
			"configuration.social_reward_policies": true, "configuration.social_reward_policy_commands": true,
			"configuration.social_reward_policy_heads": true, "wallet.social_creator_credit_receipts": true,
		}
	case m.Service == "configuration" && m.Version == 19 && m.Name == "notification_preference_erasure_authority":
		// These quoted occurrences are registry field IDs, never SQL relations.
		code = strings.NewReplacer(`"notification.preferences"`, `"preference-field"`, `'notification.preferences'`, `'preference-field'`).Replace(code)
	case m.Service == "notification" && m.Version == 6 && m.Name == "notification_preference_erasure":
		allowed = map[string]bool{
			"admin.notification_preference_erasure_approved":             true,
			"configuration.notification_preference_erasure_allowed":      true,
			"identity.notification_preference_erasure_subject_effective": true,
		}
	case m.Service == "notification" && m.Version == 7 && m.Name == "india_notification_preference_erasure":
		allowed = map[string]bool{
			"admin.india_notification_preference_erasure_approved":       true,
			"configuration.notification_preference_erasure_allowed":      true,
			"identity.notification_preference_erasure_subject_effective": true,
		}
	case m.Service == "configuration" && m.Version == 20 && m.Name == "scoped_account_erasure_retention":
		code = strings.ReplaceAll(code, `'media.private_assets'`, `'private-media-field'`)
	case m.Service == "media" && m.Version == 9 && m.Name == "private_media_erasure_jobs",
		m.Service == "media" && m.Version == 10 && m.Name == "expired_identity_document_erasure":
		allowed = map[string]bool{
			"admin.scoped_account_erasure_approved":               true,
			"configuration.scoped_account_erasure_retention_days": true,
			"identity.scoped_account_erasure_subject_effective":   true,
		}
	case m.Service == "media" && m.Version == 11 && m.Name == "ready_identity_document_erasure":
		allowed = map[string]bool{
			"admin.scoped_account_erasure_approved":               true,
			"admin.ready_identity_document_erasure_approved":      true,
			"configuration.scoped_account_erasure_retention_days": true,
			"identity.scoped_account_erasure_subject_effective":   true,
			"supply.private_identity_document_referenced":         true,
			"fulfillment.private_identity_document_referenced":    true,
		}
	case m.Service == "media" && m.Version == 12 && m.Name == "private_delivery_evidence_write_fence":
		allowed = map[string]bool{
			"fulfillment.private_delivery_signature_write_fence_installed": true,
			"fulfillment.private_delivery_signature_unused_after":          true,
		}
	case m.Service == "media" && m.Version == 13 && m.Name == "unused_delivery_signature_erasure":
		allowed = map[string]bool{
			"admin.unused_delivery_signature_erasure_approved":             true,
			"configuration.scoped_account_erasure_retention_days":          true,
			"identity.scoped_account_erasure_subject_effective":            true,
			"fulfillment.private_delivery_signature_write_fence_installed": true,
			"fulfillment.private_delivery_signature_unused_after":          true,
		}
	case m.Service == "media" && m.Version == 15 && m.Name == "bound_delivery_signature_erasure":
		allowed = map[string]bool{
			"admin.bound_delivery_signature_erasure_approved":              true,
			"configuration.scoped_account_erasure_retention_days":          true,
			"identity.scoped_account_erasure_subject_effective":            true,
			"fulfillment.private_delivery_signature_write_fence_installed": true,
			"fulfillment.private_delivery_signature_unused_after":          true,
		}
	case m.Service == "media" && m.Version == 16 && m.Name == "bound_delivery_signature_restore":
		allowed = map[string]bool{"admin.bound_delivery_signature_erasure_approved": true}
	case m.Service == "media" && m.Version == 17 && m.Name == "bound_signature_restore_recovery_authority",
		m.Service == "media" && m.Version == 18 && m.Name == "bound_signature_restore_recovery_leases":
		allowed = map[string]bool{
			"admin.bound_delivery_signature_restore_recovery_approved": true,
			"configuration.scoped_account_erasure_retention_days":      true,
			"identity.scoped_account_erasure_subject_effective":        true,
		}
	case m.Service == "supply" && m.Version == 10 && m.Name == "private_identity_document_references",
		m.Service == "fulfillment" && m.Version == 26 && m.Name == "private_identity_document_references":
		allowed = map[string]bool{
			"media.private_identity_document_reference_guard_installed": true,
			"media.private_identity_document_reference_allowed":         true,
		}
	case m.Service == "fulfillment" && m.Version == 29 && m.Name == "delivery_signature_write_fence":
		allowed = map[string]bool{
			"media.private_delivery_signature_reference_guard_installed": true,
			"media.private_delivery_signature_reference_allowed":         true,
			"media.private_delivery_photo_reference_allowed":             true,
		}
	case m.Service == "supply" && m.Version == 8 && m.Name == "vendor_bank_replacement":
		allowed = map[string]bool{
			"admin.scoped_vendor_bank_replacement_approved":          true,
			"bankverification.lock_vendor_bank_replacement_evidence": true,
			"fulfillment.vendor_bank_replacement_is_idle":            true,
			"identity.participant_is_operational":                    true,
		}
	case m.Service == "supply" && m.Version == 12 && m.Name == "governed_boost_rates":
		allowed = map[string]bool{"admin.approved_vendor_boost_rate": true}
	case m.Service == "commerce" && m.Version == 14 && m.Name == "saved_address_erasure":
		allowed = map[string]bool{
			"admin.scoped_account_erasure_approved":               true,
			"configuration.scoped_account_erasure_retention_days": true,
			"configuration.saved_address_geography_retained":      true,
			"identity.scoped_account_erasure_subject_effective":   true,
			"ordering.saved_address_history_retained":             true,
			"booking.saved_address_history_retained":              true,
			"fulfillment.saved_address_routing_retained":          true,
		}
	case m.Service == "commerce" && m.Version == 15 && m.Name == "saved_address_separable_history":
		allowed = map[string]bool{
			"admin.scoped_account_erasure_approved":               true,
			"configuration.scoped_account_erasure_retention_days": true,
			"configuration.saved_address_geography_retained":      true,
			"identity.scoped_account_erasure_subject_effective":   true,
			"ordering.saved_address_closed_purchase_links":        true,
			"booking.saved_address_history_retained":              true,
			"fulfillment.saved_address_routing_retained":          true,
			"fulfillment.saved_address_closed_deliveries":         true,
		}
	case m.Service == "commerce" && m.Version == 16 && m.Name == "saved_address_restore_manifest":
		allowed = map[string]bool{
			"admin.scoped_account_erasure_approved":               true,
			"configuration.scoped_account_erasure_retention_days": true,
		}
	case m.Service == "commerce" && m.Version == 17 && m.Name == "saved_address_closed_booking_history":
		allowed = map[string]bool{"booking.saved_address_closed_history_fingerprint": true}
	case m.Service == "commerce" && m.Version == 18 && m.Name == "saved_address_exact_product_restore":
		allowed = map[string]bool{
			"admin.scoped_account_erasure_approved":                     true,
			"configuration.scoped_account_erasure_retention_days":       true,
			"identity.scoped_account_erasure_subject_effective":         true,
			"ordering.saved_address_exact_product_history":              true,
			"payment.saved_address_checkout_hosted_capture_fingerprint": true,
			"fulfillment.saved_address_delivered_product_fingerprint":   true,
		}
	case m.Service == "commerce" && m.Version == 19 && m.Name == "saved_address_points_product_restore":
		allowed = map[string]bool{
			"ordering.saved_address_points_product_history":             true,
			"payment.saved_address_checkout_hosted_capture_fingerprint": true,
			"fulfillment.saved_address_delivered_product_fingerprint":   true,
			"wallet.saved_address_checkout_points_debit_fingerprint":    true,
		}
	case m.Service == "commerce" && m.Version == 20 && m.Name == "saved_address_cash_product_restore":
		allowed = map[string]bool{
			"ordering.saved_address_cash_product_history":               true,
			"payment.saved_address_checkout_hosted_capture_fingerprint": true,
			"payment.saved_address_checkout_wallet_marker_fingerprint":  true,
			"payment.saved_address_cash_topup_funding_fingerprint":      true,
			"fulfillment.saved_address_delivered_product_fingerprint":   true,
			"wallet.saved_address_checkout_points_debit_fingerprint":    true,
			"wallet.saved_address_catalog_cash_debit_fingerprint":       true,
		}
	case m.Service == "commerce" && m.Version == 21 && m.Name == "saved_address_shipped_product_restore":
		allowed = map[string]bool{
			"ordering.saved_address_shipped_product_history":                    true,
			"payment.saved_address_checkout_hosted_capture_fingerprint":         true,
			"fulfillment.saved_address_delivered_product_fingerprint":           true,
			"fulfillment.saved_address_delivered_product_shipments_fingerprint": true,
			"wallet.saved_address_checkout_points_debit_fingerprint":            true,
		}
	case m.Service == "commerce" && m.Version == 22 && m.Name == "saved_address_zero_product_restore":
		allowed = map[string]bool{
			"ordering.saved_address_cash_product_history":               true,
			"payment.saved_address_checkout_hosted_capture_fingerprint": true,
			"payment.saved_address_checkout_wallet_marker_fingerprint":  true,
			"fulfillment.saved_address_delivered_product_fingerprint":   true,
			"wallet.saved_address_checkout_points_debit_fingerprint":    true,
			"wallet.saved_address_catalog_cash_debit_fingerprint":       true,
		}
	case m.Service == "commerce" && m.Version == 23 && m.Name == "saved_address_zero_shipped_product_restore":
		allowed = map[string]bool{
			"ordering.saved_address_shipped_product_history":                    true,
			"payment.saved_address_checkout_hosted_capture_fingerprint":         true,
			"payment.saved_address_checkout_wallet_marker_fingerprint":          true,
			"fulfillment.saved_address_delivered_product_fingerprint":           true,
			"fulfillment.saved_address_delivered_product_shipments_fingerprint": true,
			"wallet.saved_address_checkout_points_debit_fingerprint":            true,
		}
	case m.Service == "commerce" && m.Version == 24 && m.Name == "saved_address_cash_shipped_product_restore":
		allowed = map[string]bool{
			"ordering.saved_address_shipped_product_history":                    true,
			"ordering.saved_address_cash_shipped_product_history":               true,
			"payment.saved_address_checkout_hosted_capture_fingerprint":         true,
			"payment.saved_address_checkout_wallet_marker_fingerprint":          true,
			"fulfillment.saved_address_delivered_product_fingerprint":           true,
			"fulfillment.saved_address_delivered_product_shipments_fingerprint": true,
			"wallet.saved_address_checkout_points_debit_fingerprint":            true,
			"wallet.saved_address_catalog_cash_debit_fingerprint":               true,
		}
	case m.Service == "commerce" && m.Version == 29 && m.Name == "saved_address_carrier_restore":
		allowed = map[string]bool{
			"ordering.saved_address_carrier_product_history":                    true,
			"ordering.saved_address_carrier_delivery_sources":                   true,
			"ordering.saved_address_shipped_product_history":                    true,
			"ordering.saved_address_cash_shipped_product_history":               true,
			"fulfillment.saved_address_carrier_delivery_ready":                  true,
			"fulfillment.saved_address_carrier_delivery_fingerprint":            true,
			"fulfillment.saved_address_delivered_product_fingerprint":           true,
			"fulfillment.saved_address_delivered_product_shipments_fingerprint": true,
			"payment.saved_address_checkout_hosted_capture_fingerprint":         true,
			"payment.saved_address_checkout_wallet_marker_fingerprint":          true,
			"wallet.saved_address_checkout_points_debit_fingerprint":            true,
			"wallet.saved_address_catalog_cash_debit_fingerprint":               true,
		}
	case m.Service == "booking" && m.Version == 16 && m.Name == "saved_address_closed_history":
		allowed = map[string]bool{
			"payment.saved_address_booking_deposit_closed":      true,
			"commerce.reapply_restored_booking_address_erasure": true,
		}
	case m.Service == "booking" && m.Version == 17 && m.Name == "saved_address_settled_booking_tender":
		allowed = map[string]bool{
			"payment.saved_address_booking_deposit_closed":        true,
			"payment.saved_address_booking_hosted_capture_closed": true,
			"wallet.saved_address_booking_points_debit_closed":    true,
		}
	case m.Service == "booking" && m.Version == 18 && m.Name == "saved_address_cash_wallet_booking_tender":
		allowed = map[string]bool{
			"payment.saved_address_booking_deposit_closed":        true,
			"payment.saved_address_booking_hosted_capture_closed": true,
			"payment.saved_address_booking_wallet_marker_closed":  true,
			"wallet.saved_address_booking_cash_debit_closed":      true,
			"wallet.saved_address_booking_points_debit_closed":    true,
		}
	case m.Service == "wallet" && m.Version == 13 && m.Name == "saved_address_booking_cash_receipt":
		allowed = map[string]bool{"payment.saved_address_cash_topup_funding_closed": true}
	case m.Service == "wallet" && m.Version == 15 && m.Name == "saved_address_catalog_cash_receipt":
		allowed = map[string]bool{"payment.saved_address_cash_topup_funding_fingerprint": true}
	case m.Service == "ordering" && m.Version == 14 && m.Name == "saved_address_retention_reader",
		m.Service == "booking" && m.Version == 15 && m.Name == "saved_address_retention_reader":
		allowed = map[string]bool{"commerce.saved_address_write_allowed": true}
	default:
		return denied()
	}
	references := regexp.MustCompile(`(?i)\b"?`+regexp.QuoteMeta(schema)+`"?\s*\.\s*"?([a-z_][a-z0-9_]*)"?`).FindAllStringSubmatch(code, -1)
	for _, reference := range references {
		if !allowed[schema+"."+strings.ToLower(reference[1])] {
			return denied()
		}
	}
	target := `"?` + regexp.QuoteMeta(schema) + `"?(?:\s*\.|\b)`
	mutation := `(?is)\b(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM|TRUNCATE(?:\s+TABLE)?|(?:CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(?:TABLE|VIEW|MATERIALIZED\s+VIEW|FUNCTION|PROCEDURE|SCHEMA|INDEX|TYPE|SEQUENCE)(?:\s+IF\s+(?:NOT\s+)?EXISTS)?)\s+(?:ONLY\s+)?` + target
	if regexp.MustCompile(mutation).MatchString(code) || regexp.MustCompile(`(?is)\b(?:GRANT|REVOKE)\b[^;]*\bON\b[^;]*`+target).MatchString(code) {
		return denied()
	}
	for _, role := range regexp.MustCompile(`(?i)\bSET\s+ROLE\s+"?([a-z0-9_]+)"?`).FindAllStringSubmatch(m.Up, -1) {
		if strings.ToLower(role[1]) != "planext4u_"+m.Service+"_owner" {
			return denied()
		}
	}
	if regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+)?AUTHORIZATION\b`).MatchString(m.Up) {
		return denied()
	}
	return nil
}

type Runner struct{ connection *pgx.Conn }

func NewRunner(connection *pgx.Conn) (*Runner, error) {
	if connection == nil {
		return nil, errors.New("migration connection is required")
	}
	return &Runner{connection: connection}, nil
}

func (runner *Runner) Up(ctx context.Context, migrations []Migration, service string) error {
	if err := runner.prepare(ctx); err != nil {
		return err
	}
	items := selected(migrations, service, false)
	for _, migration := range items {
		tx, err := runner.connection.Begin(ctx)
		if err != nil {
			return err
		}
		var checksum string
		err = tx.QueryRow(ctx, `SELECT checksum FROM platform_migrations.applied WHERE service = $1 AND version = $2`, migration.Service, migration.Version).Scan(&checksum)
		if err == nil {
			if checksum != migration.Checksum {
				_ = tx.Rollback(ctx)
				return fmt.Errorf("migration checksum drift for %s/%06d", migration.Service, migration.Version)
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			_ = tx.Rollback(ctx)
			return err
		}
		if _, err = tx.Exec(ctx, migration.Up); err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO platform_migrations.applied(service, version, name, checksum) VALUES ($1, $2, $3, $4)`, migration.Service, migration.Version, migration.Name, migration.Checksum)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s/%06d: %w", migration.Service, migration.Version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (runner *Runner) Down(ctx context.Context, migrations []Migration, service string, steps int) error {
	if steps < 1 {
		return errors.New("down migration steps must be positive")
	}
	if err := runner.prepare(ctx); err != nil {
		return err
	}
	items := selected(migrations, service, true)
	applied := 0
	for _, migration := range items {
		if applied >= steps && service != "all" {
			break
		}
		var exists bool
		if err := runner.connection.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM platform_migrations.applied WHERE service = $1 AND version = $2)`, migration.Service, migration.Version).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		tx, err := runner.connection.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, migration.Down); err == nil {
			_, err = tx.Exec(ctx, `DELETE FROM platform_migrations.applied WHERE service = $1 AND version = $2`, migration.Service, migration.Version)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("revert migration %s/%06d: %w", migration.Service, migration.Version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		applied++
	}
	return nil
}

func (runner *Runner) prepare(ctx context.Context) error {
	_, err := runner.connection.Exec(ctx, `
CREATE SCHEMA IF NOT EXISTS platform_migrations;
REVOKE ALL ON SCHEMA platform_migrations FROM PUBLIC;
CREATE TABLE IF NOT EXISTS platform_migrations.applied (
  service text NOT NULL,
  version bigint NOT NULL,
  name text NOT NULL,
  checksum char(64) NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (service, version)
);`)
	return err
}

func selected(migrations []Migration, service string, reverse bool) []Migration {
	var result []Migration
	for _, migration := range migrations {
		if service == "" || service == "all" || migration.Service == service {
			result = append(result, migration)
		}
	}
	sortMigrations(result, reverse)
	return result
}

func sortMigrations(migrations []Migration, reverse bool) {
	order := func(service string) int {
		for index, candidate := range serviceOrder {
			if candidate == service {
				return index
			}
		}
		return len(serviceOrder)
	}
	sort.Slice(migrations, func(i, j int) bool {
		left, right := order(migrations[i].Service), order(migrations[j].Service)
		if reverse {
			if left == right {
				return migrations[i].Version > migrations[j].Version
			}
			return left > right
		}
		if left == right {
			return migrations[i].Version < migrations[j].Version
		}
		return left < right
	})
}

func contains(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}
