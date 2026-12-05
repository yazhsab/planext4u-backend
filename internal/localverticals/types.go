package localverticals

import (
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"time"
)

var (
	ErrInvalidRequest      = errors.New("invalid local vertical request")
	ErrNotFound            = errors.New("local vertical resource not found")
	ErrForbidden           = errors.New("local vertical action forbidden")
	ErrConflict            = errors.New("local vertical revision conflict")
	ErrIdempotencyConflict = errors.New("local vertical idempotency conflict")
	ErrMFARequired         = errors.New("local vertical administration requires mfa")
)

type Actor struct {
	TenantID    string
	Country     string
	Subject     string
	Roles       []string
	MFAVerified bool
}

type Money struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

type HomeEstimate struct {
	Version           string            `json:"version,omitempty"`
	Availability      string            `json:"availability"`
	Source            string            `json:"source"`
	Confidence        string            `json:"confidence,omitempty"`
	UnavailableReason string            `json:"unavailable_reason,omitempty"`
	Amount            *Money            `json:"amount,omitempty"`
	PricePerArea      *Money            `json:"price_per_area,omitempty"`
	LowerBound        *Money            `json:"lower_bound,omitempty"`
	UpperBound        *Money            `json:"upper_bound,omitempty"`
	AsOf              *time.Time        `json:"as_of,omitempty"`
	ExpiresAt         *time.Time        `json:"expires_at,omitempty"`
	SampleCount       int               `json:"sample_count,omitempty"`
	Factors           map[string]string `json:"factors"`
	GeneratedAt       time.Time         `json:"generated_at"`
}

type HomeListing struct {
	ApproximateLocation  *HomeApproximateLocation `json:"approximate_location,omitempty"`
	valuationFactsDigest string
	planSessionID        string
	ID                   string       `json:"id"`
	Revision             int64        `json:"revision"`
	OwnerID              string       `json:"owner_id"`
	Title                string       `json:"title"`
	PropertyType         string       `json:"property_type"`
	Purpose              string       `json:"purpose"`
	Locality             string       `json:"locality"`
	Latitude             float64      `json:"latitude"`
	Longitude            float64      `json:"longitude"`
	AreaSqFt             int          `json:"area_sq_ft"`
	Bedrooms             int          `json:"bedrooms"`
	Price                Money        `json:"price"`
	Amenities            []string     `json:"amenities"`
	MediaAssetIDs        []string     `json:"media_asset_ids"`
	Status               string       `json:"status"`
	KYCVerified          bool         `json:"kyc_verified"`
	Plan                 string       `json:"plan"`
	FeaturedUntil        *time.Time   `json:"featured_until,omitempty"`
	Estimate             HomeEstimate `json:"estimate"`
	AllowedActions       []string     `json:"allowed_actions"`
	CreatedAt            time.Time    `json:"created_at"`
	UpdatedAt            time.Time    `json:"updated_at"`
	tenantID             string
	country              string
}

type HomeSearch struct {
	CenterLatitude  *float64
	CenterLongitude *float64
	RadiusKM        *float64
	Query           string
	Locality        string
	PropertyType    string
	Purpose         string
	MinPrice        int64
	MaxPrice        int64
	Cursor          string
	Limit           int
}

type HomePage struct {
	SearchArea *HomeSearchArea `json:"search_area,omitempty"`
	Items      []HomeListing   `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

type HomeListingRequest struct {
	Title         string   `json:"title"`
	PropertyType  string   `json:"property_type"`
	Purpose       string   `json:"purpose"`
	Locality      string   `json:"locality"`
	Latitude      float64  `json:"latitude"`
	Longitude     float64  `json:"longitude"`
	AreaSqFt      int      `json:"area_sq_ft"`
	Bedrooms      int      `json:"bedrooms"`
	Price         Money    `json:"price"`
	Amenities     []string `json:"amenities"`
	MediaAssetIDs []string `json:"media_asset_ids"`
}

type Inquiry struct {
	Revision       int64     `json:"revision"`
	ListingTitle   string    `json:"listing_title"`
	Response       string    `json:"response,omitempty"`
	AllowedActions []string  `json:"allowed_actions"`
	UpdatedAt      time.Time `json:"updated_at"`
	ID             string    `json:"id"`
	ListingID      string    `json:"listing_id"`
	BuyerID        string    `json:"buyer_id"`
	Message        string    `json:"message"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
}

type Visit struct {
	Revision       int64     `json:"revision"`
	ListingTitle   string    `json:"listing_title"`
	AllowedActions []string  `json:"allowed_actions"`
	UpdatedAt      time.Time `json:"updated_at"`
	ID             string    `json:"id"`
	ListingID      string    `json:"listing_id"`
	VisitorID      string    `json:"visitor_id"`
	ScheduledAt    time.Time `json:"scheduled_at"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
}

type ClassifiedListing struct {
	PublisherKind                              string                  `json:"publisher_kind,omitempty"`
	VendorTier                                 string                  `json:"vendor_tier,omitempty"`
	Location                                   *classifiedgeo.Location `json:"registered_location,omitempty"`
	GeographyStatus                            string                  `json:"geography_status,omitempty"`
	Job                                        *ClassifiedJob          `json:"job,omitempty"`
	Matrimony                                  *ClassifiedMatrimony    `json:"matrimony,omitempty"`
	registeredCityID, registeredNeighborhoodID string
	planSessionID                              string
	ID                                         string     `json:"id"`
	Revision                                   int64      `json:"revision"`
	OwnerID                                    string     `json:"owner_id"`
	Category                                   string     `json:"category"`
	Title                                      string     `json:"title"`
	Description                                string     `json:"description"`
	Price                                      Money      `json:"price"`
	Locality                                   string     `json:"locality"`
	MediaAssetIDs                              []string   `json:"media_asset_ids"`
	Status                                     string     `json:"status"`
	Plan                                       string     `json:"plan"`
	ContactMasked                              string     `json:"contact_masked"`
	ContactRevealed                            string     `json:"contact_revealed,omitempty"`
	WhatsAppEnabled                            bool       `json:"whatsapp_enabled"`
	ExpiresAt                                  time.Time  `json:"expires_at"`
	FeaturedUntil                              *time.Time `json:"featured_until,omitempty"`
	ReportCount                                int        `json:"report_count"`
	AllowedActions                             []string   `json:"allowed_actions"`
	CreatedAt                                  time.Time  `json:"created_at"`
	UpdatedAt                                  time.Time  `json:"updated_at"`
	tenantID                                   string
	country                                    string
	contact                                    string
	encryptedContact                           []byte
}

type ClassifiedRequest struct {
	CityID          string               `json:"city_id,omitempty"`
	NeighborhoodID  string               `json:"neighborhood_id,omitempty"`
	Job             *ClassifiedJob       `json:"job,omitempty"`
	Matrimony       *ClassifiedMatrimony `json:"matrimony,omitempty"`
	Category        string               `json:"category"`
	Title           string               `json:"title"`
	Description     string               `json:"description"`
	Price           Money                `json:"price"`
	Locality        string               `json:"locality"`
	MediaAssetIDs   []string             `json:"media_asset_ids"`
	Contact         string               `json:"contact"`
	WhatsAppEnabled bool                 `json:"whatsapp_enabled"`
}

type ClassifiedSearch struct {
	ViewerAddressID string
	GeographyKind   string
	GeographyID     string
	EmploymentType  string
	WorkMode        string
	MinSalaryMinor  int64
	MaxSalaryMinor  int64
	SalaryPeriod    string
	MinimumAge      int
	MaximumAge      int
	Gender          string
	Query           string
	Category        string
	Locality        string
	Cursor          string
	Limit           int
}

type ClassifiedPage struct {
	Items      []ClassifiedListing `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

// MediaPresentation is the only media shape permitted on public local-market
// projections. Raw media asset identifiers stay confined to owner command
// responses until the media service has produced a browser-safe presentation.
type MediaPresentation struct {
	AssetID     string     `json:"asset_id,omitempty"`
	ResolvePath string     `json:"resolve_path,omitempty"`
	URL         string     `json:"url"`
	ContentType string     `json:"content_type"`
	Width       int        `json:"width"`
	Height      int        `json:"height"`
	AltText     string     `json:"alt_text"`
	ExpiresAt   *time.Time `json:"expires_at"`
}

type PublicHomeListing struct {
	ApproximateLocation *HomeApproximateLocation `json:"approximate_location,omitempty"`
	ID                  string                   `json:"id"`
	Revision            int64                    `json:"revision"`
	Title               string                   `json:"title"`
	PropertyType        string                   `json:"property_type"`
	Purpose             string                   `json:"purpose"`
	Locality            string                   `json:"locality"`
	AreaSqFt            int                      `json:"area_sq_ft"`
	Bedrooms            int                      `json:"bedrooms"`
	Price               Money                    `json:"price"`
	Amenities           []string                 `json:"amenities"`
	Media               []MediaPresentation      `json:"media"`
	KYCVerified         bool                     `json:"kyc_verified"`
	Plan                string                   `json:"plan"`
	FeaturedUntil       *time.Time               `json:"featured_until,omitempty"`
	Estimate            HomeEstimate             `json:"estimate"`
	AllowedActions      []string                 `json:"allowed_actions"`
	CreatedAt           time.Time                `json:"created_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
}

type PublicHomePage struct {
	SearchArea *HomeSearchArea     `json:"search_area,omitempty"`
	Items      []PublicHomeListing `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

type PublicClassifiedListing struct {
	PublisherKind   string                  `json:"publisher_kind,omitempty"`
	VendorTier      string                  `json:"vendor_tier,omitempty"`
	Location        *classifiedgeo.Location `json:"registered_location,omitempty"`
	GeographyStatus string                  `json:"geography_status,omitempty"`
	Job             *ClassifiedJob          `json:"job,omitempty"`
	Matrimony       *ClassifiedMatrimony    `json:"matrimony,omitempty"`
	ID              string                  `json:"id"`
	Revision        int64                   `json:"revision"`
	Category        string                  `json:"category"`
	Title           string                  `json:"title"`
	Description     string                  `json:"description"`
	Price           Money                   `json:"price"`
	Locality        string                  `json:"locality"`
	Media           []MediaPresentation     `json:"media"`
	Plan            string                  `json:"plan"`
	ContactMasked   string                  `json:"contact_masked"`
	WhatsAppEnabled bool                    `json:"whatsapp_enabled"`
	ExpiresAt       time.Time               `json:"expires_at"`
	FeaturedUntil   *time.Time              `json:"featured_until,omitempty"`
	AllowedActions  []string                `json:"allowed_actions"`
	CreatedAt       time.Time               `json:"created_at"`
	UpdatedAt       time.Time               `json:"updated_at"`
}

type PublicClassifiedPage struct {
	Items      []PublicClassifiedListing `json:"items"`
	NextCursor string                    `json:"next_cursor,omitempty"`
}

type ClassifiedContactDisclosure struct {
	ListingID string `json:"listing_id"`
	Contact   string `json:"contact"`
}

type ContactRequest struct {
	Channel string `json:"channel"`
	Consent bool   `json:"consent"`
}

type ReportRequest struct {
	Reason  string `json:"reason"`
	Details string `json:"details"`
}

type Configuration struct {
	TenantID          string
	Country           string
	Currency          string
	KYCVerifiedOwners []string
	ReviewTerms       []string
	Homes             []HomeListing
	Classifieds       []ClassifiedListing
	SeedContacts      map[string]string
}
