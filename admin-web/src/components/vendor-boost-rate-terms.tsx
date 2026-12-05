import {type VendorBoostRateHead, type VendorBoostRateScope, type VendorBoostRateTerms} from "../api/vendor-boost-rates";
import {franchiseMoney} from "../pages/franchise-money";
import "./vendor-boost-rate-terms.css";

export function VendorBoostRateDetails({scope, terms, revision, target}: {
  scope: VendorBoostRateScope;
  terms: VendorBoostRateHead | VendorBoostRateTerms;
  revision: number;
  target: string;
}) {
  return <dl className="boost-rate-terms">
    <div><dt>Placement</dt><dd><code>{scope.placement_code}</code></dd></div>
    <div><dt>Duration</dt><dd>{scope.duration_seconds} seconds</dd></div>
    <div><dt>Rate revision</dt><dd>{revision}</dd></div>
    <div><dt>Rate ID</dt><dd><code>{target}</code></dd></div>
    <div><dt>Availability</dt><dd>{terms.state === "AVAILABLE" ? "Available" : "Paused"}</dd></div>
    <div><dt>Currency</dt><dd>{terms.currency}</dd></div>
    {terms.state === "AVAILABLE" && <div><dt>Price</dt><dd>{franchiseMoney(terms.price_minor, terms.currency)}</dd></div>}
    <div><dt>Effective from</dt><dd><time dateTime={terms.effective_at}>{terms.effective_at}</time></dd></div>
    {terms.state === "AVAILABLE" && <div><dt>Expires at</dt><dd><time dateTime={terms.expires_at}>{terms.expires_at}</time></dd></div>}
    <div className="boost-rate-digest"><dt>Evidence SHA-256</dt><dd><code>{terms.evidence_sha256}</code></dd></div>
  </dl>;
}
