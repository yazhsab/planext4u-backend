# Private home discovery and explicit seller contact handoff

Updated: 2026-11-04.

Homes search accepts the optional `center_latitude,center_longitude,radius_km`
query tuple. All three must be provided together, numbers must be finite and
within geographic bounds, and radius must be 10–200 km. Property creation/edit
also requires explicitly supplied coordinates; omitted/null fields cannot silently
become a fabricated zero location. Explicit zero coordinates remain valid. Repeated/empty parameters,
partial tuples and smaller/finer radii are rejected. The server normalizes the
search center and every listing into PUBLIC_HOME_GRID_V1 cells. Latitude bands
are 0.05 degrees; longitude cells expand with latitude so they keep comparable
physical width. Polar cap cells use the pole and dateline aliases share a cell.
The public point carries `precision_meters:8000`, a conservative area bound.

Public listing/detail responses add `approximate_location` with
`center_latitude,center_longitude,precision_meters`. Radius pages add `search_area`
with the same fields and `radius_km`. Private owner latitude/longitude remain
absent from public DTOs. The actual predicate uses only public grid centers, and
ranking/keyset ordering never uses private distance. Consequently repeated radius
queries cannot distinguish two private properties/positions in one public cell.
No exact distance, private coordinate, hidden boundary or private-coordinate sort
is exposed. Existing current owner-verification/publication/scope gates still
apply before a row becomes discoverable.

The customer chooses either manual search coordinates or an explicit current-
location action. Permission denial never submits a substitute center. The app
coarsens the chosen fix before sending the request, so the API query contains only
the public center. The backend normalizes it again. Request results must echo the
chosen radius and an appropriately bounded approximate center consistently across
pages. A late response cannot replace cleared/disposed search state. Search fields
stay transient in the owning route, and the customer can clear the area filter.
The ordinary accessible result list remains available without location or maps.

A home's Map action opens the approximate area in the external OpenStreetMap
viewer using only the coarse point. It is an explicit user action. This uses the
existing url_launcher dependency and the documented
[OpenStreetMap marker/map sharing URL](https://wiki.openstreetmap.org/wiki/Browsing#Other_URL_tricks).
The app requests no map tiles, uses no paid map provider and never passes exact
owner coordinates to the map destination. The UI labels the 8 km uncertainty and
asks buyers to confirm a meeting address privately with the owner.

Classified contact is disclosed only after the existing explicit consent command.
The typed response must match the requested listing. Phone values allow digits
and common formatting, and are normalized to 8–15 digits with an optional leading
plus. URLs, query strings, extensions/dialer commands and embedded control text
are rejected. Enabling WhatsApp for a new/edited contact requires an explicit
international plus country code; the app does not invent a country prefix.
An omitted/empty edit keeps the encrypted contact, and a new WhatsApp flag cannot
silently promote an unsuitable stored number.

After disclosure, separate explicit buttons open the phone dialer (`tel:`) or a
fixed HTTPS `wa.me/{international digits}` URL. The app never includes message
text, sends a message or initiates an automatic call. A local legacy phone number
can remain usable in the dialer while the UI explains why WhatsApp needs an
international number. If an external app cannot open, the contact and listing
remain accessible with retry feedback.

Apply local_verticals migration8 before this runtime. It owns immutable grid and
coarse-distance SQL helpers plus a tenant/country public-cell search index; the
runtime readiness check requires the helper. Go and isolated PostgreSQL tests
cover partial/nonfinite bounds, identical membership across within-cell private
positions, exact-coordinate non-disclosure, cell uncertainty, polar/dateline
parity and tenant/country isolation. Pinned Flutter tests cover manual/denied
location, coarse-only request/map URLs, response identity, strict handoff targets
and separate consent/external actions. External browser/dialer/WhatsApp acceptance
on representative staging devices remains release evidence.
