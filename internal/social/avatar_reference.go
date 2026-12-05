package social

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

// The media authority verifies scope, ownership, READY state and the actual
// sanitized visual-processing receipt. A client assertion cannot bind an avatar.
func (service *PostgresService) validateOwnerAvatar(ctx context.Context, actor Actor, id string) error {
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(id) {
		return ErrInvalidRequest
	}
	return media.ValidatePrivateReference(ctx, service.mediaValidator, actor.TenantID, actor.Country, actor.Subject, id, media.PurposeAvatar)
}
func (service *Service) validateOwnerAvatar(ctx context.Context, actor Actor, id string) error {
	if !validCustomer(actor) || !safeID(id) {
		return ErrInvalidRequest
	}
	return media.ValidatePrivateReference(ctx, service.mediaValidator, actor.TenantID, actor.Country, actor.Subject, id, media.PurposeAvatar)
}
func (service *Service) SetMediaValidator(validator media.ReferenceValidator) {
	service.mediaValidator = validator
}
