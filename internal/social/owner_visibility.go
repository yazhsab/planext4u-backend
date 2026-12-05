package social

// ownerReadClause is assembled only from constant, server-owned SQL expressions.
// The paired runtime uses the narrow identity authority for current disablement
// and effective deletion. Session logout does not remove published content.
// Legacy isolated social-only installations remain explicitly unpaired; failure
// of a paired authority is an SQL error, never a fallback to public visibility.
func (service *PostgresService) ownerReadClause(tenant, country, owner string) string {
	if !service.recipientDiscovery.Load() {
		return ""
	}
	return " AND identity.social_messaging_allowed(" + tenant + "::text," + country + "::text," + owner + "::text)"
}

func (service *PostgresService) visiblePostsClause() string {
	return socialVisibleClause + service.ownerReadClause("p.tenant_id", "p.country", "p.author_identity_id")
}
