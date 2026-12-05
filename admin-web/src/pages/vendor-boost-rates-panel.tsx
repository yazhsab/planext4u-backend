import {useState} from "react";
import {useMutation, useQuery, useQueryClient} from "@tanstack/react-query";
import {Link} from "react-router";
import {APIError, submitOperation, type AdminOperationInput, type AdminSession} from "../api/client";
import {
  boostDuration, boostPlacement, boostRateCurrency, canPublishVendorBoostRates, canReadVendorBoostRates,
  getVendorBoostRates, laterBoostInstant, parseVendorBoostRateChange, vendorBoostRateAction, vendorBoostRateQueryKey,
  vendorBoostRateTerms, type VendorBoostRateHead, type VendorBoostRateScope,
} from "../api/vendor-boost-rates";
import {Badge} from "../components/badge";
import {Button} from "../components/button";
import {field} from "../components/governed-form";
import {VendorBoostRateDetails} from "../components/vendor-boost-rate-terms";
import {moneyToMinor} from "./franchise-money";

export function VendorBoostRatesPanel({session}: {session: AdminSession}) {
  const country = session.selected_country;
  const permitted = canReadVendorBoostRates(session);
  const [placement, setPlacement] = useState("");
  const [duration, setDuration] = useState("");
  const [scope, setScope] = useState<VendorBoostRateScope>();
  const [error, setError] = useState("");
  const availability = useQuery({
    queryKey: vendorBoostRateQueryKey(session),
    queryFn: ({signal}) => getVendorBoostRates(country, undefined, signal),
    enabled: permitted,
    retry: false,
  });
  const enabled = !availability.isError && availability.data?.enabled === true;
  const head = useQuery({
    queryKey: vendorBoostRateQueryKey(session, scope),
    queryFn: ({signal}) => getVendorBoostRates(country, scope, signal),
    enabled: enabled && scope !== undefined,
    retry: false,
  });
  if (!permitted) return null;

  return <section className="panel promotion-library boost-rate-panel" aria-labelledby="vendor-boost-rate-title">
    <div className="section-heading">
      <div><p className="eyebrow">Vendor placements · {country}</p><h2 id="vendor-boost-rate-title">Vendor Boost rates</h2>
        <p>Set the rate for a placement and duration. A different administrator reviews the exact terms before publication.</p></div>
      <Badge tone={enabled ? "success" : "neutral"}>{enabled ? "Publication enabled" : "Publication unavailable"}</Badge>
    </div>
    {availability.isPending && <p role="status">Checking Boost rate publication availability…</p>}
    {!enabled && !availability.isPending && <div className="boost-rate-unavailable">
      <p>{availability.isError && !(availability.error instanceof APIError && availability.error.status === 404)
        ? "Boost rate publication availability could not be verified." : "Boost rate publication is off for this workspace."}</p>
      {availability.isError && <Button type="button" variant="secondary" onClick={() => {void availability.refetch();}}>Retry availability</Button>}
    </div>}
    {enabled && <>
      <form className="promotion-form" aria-label="Find an approved Boost rate" onSubmit={event => {
        event.preventDefault();
        setError("");
        const code = boostPlacement.safeParse(placement.trim());
        const seconds = boostDuration.safeParse(/^[1-9][0-9]*$/.test(duration) ? Number(duration) : NaN);
        if (!code.success || !seconds.success) {
          setError("Use an uppercase placement code and a positive whole duration in seconds.");
          return;
        }
        if (scope?.placement_code === code.data && scope.duration_seconds === seconds.data) {
          void head.refetch();
          return;
        }
        setScope({placement_code: code.data, duration_seconds: seconds.data});
      }}>
        <div className="promotion-field-pair">
          <label>Placement code<input value={placement} maxLength={64} required autoComplete="off" autoCapitalize="characters" spellCheck={false}
            onChange={event => {setPlacement(event.target.value); setScope(undefined); setError("");}} /></label>
          <label>Duration in seconds<input value={duration} maxLength={10} required inputMode="numeric"
            onChange={event => {setDuration(event.target.value); setScope(undefined); setError("");}} /></label>
        </div>
        <Button type="submit" variant="secondary" disabled={scope !== undefined && head.isFetching}>Check approved rate</Button>
        {error && <p role="alert">{error}</p>}
      </form>
      {scope && head.isPending && <p role="status">Reading the exact approved rate…</p>}
      {scope && head.isError && <p role="alert">The approved rate could not be verified. Check the selected scope again.</p>}
      {scope && head.data?.enabled === false && <p role="alert">Boost rate publication is now off.</p>}
      {scope && !head.isError && head.data?.enabled && <>
        <div className="promotion-approved">
          <h3>Latest approved rate</h3>
          {head.data.head ? <VendorBoostRateDetails scope={scope} terms={head.data.head} revision={head.data.head.revision} target={head.data.head.id}/>
            : <p>No approved revision for this placement and duration. The next request will start at revision 1.</p>}
        </div>
        {head.data.head?.revision === Number.MAX_SAFE_INTEGER ? <p role="alert">This rate has reached the supported revision limit.</p>
          : <BoostRateRequest key={`${scope.placement_code}:${String(scope.duration_seconds)}:${String(head.data.head?.revision ?? 0)}`}
            session={session} scope={scope} head={head.data.head} busy={head.isFetching || availability.isFetching}/>}
      </>}
    </>}
  </section>;
}

function BoostRateRequest({session, scope, head, busy}: {session: AdminSession; scope: VendorBoostRateScope; head: VendorBoostRateHead | null; busy: boolean}) {
  const queryClient = useQueryClient();
  const [state, setState] = useState("");
  const [error, setError] = useState("");
  const [identity] = useState(() => ({target: crypto.randomUUID(), correlation: crypto.randomUUID()}));
  const permitted = canPublishVendorBoostRates(session);
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const currency = boostRateCurrency(session.selected_country);
  const expectedRevision = head?.revision ?? 0;
  const mutation = useMutation({
    mutationFn: async (input: AdminOperationInput) => {
      const change = await submitOperation(input, session.csrf_token, identity.correlation);
      const terms = parseVendorBoostRateChange(change);
      if (change.country !== session.selected_country || change.requested_by !== session.subject_id ||
          change.command.target_id !== input.target_id || change.command.reason !== input.reason ||
          (change.status !== "PENDING_APPROVAL" && change.status !== "EXECUTED") ||
          !terms || Object.entries(input.payload).some(([name, value]) => Reflect.get(terms, name) !== value)) {
        throw new Error("The response could not be matched to this exact request. Check the change register before starting another request.");
      }
      return change;
    },
    onSuccess: () => {void queryClient.invalidateQueries({queryKey: ["admin", "operations"]});},
  });
  const submitted = mutation.variables;
  const parseUTC = (value: string) => {
    if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d{1,3})?)?$/.test(value)) throw new Error("Enter valid UTC dates and times.");
    const date = new Date(`${value}Z`);
    if (!Number.isFinite(date.valueOf()) || !date.toISOString().startsWith(value)) throw new Error("Enter valid UTC dates and times.");
    return date.toISOString();
  };

  return <form className="promotion-form" aria-label="Request vendor Boost rate publication" onSubmit={event => {
    event.preventDefault();
    if (!permitted || !fresh || busy || submitted || !currency) return;
    setError("");
    const data = new FormData(event.currentTarget);
    try {
      const effective = parseUTC(field(data, "effective"));
      if (Date.parse(effective) <= Date.now() || head && !laterBoostInstant(effective, head.effective_at)) {
        throw new Error("Choose a future effective time after the latest approved revision.");
      }
      const reason = field(data, "reason");
      if (reason.length < 8 || reason.length > 500) throw new Error("Enter a verified reason in 8–500 characters.");
      const terms = vendorBoostRateTerms.safeParse({
        ...scope, expected_revision: expectedRevision, state, currency, effective_at: effective,
        evidence_sha256: field(data, "evidence"),
        ...(state === "AVAILABLE" ? {price_minor: moneyToMinor(field(data, "price")), expires_at: parseUTC(field(data, "expires"))} : {}),
      });
      if (!terms.success) throw new Error("Check availability, the evidence SHA-256, and any price and expiry.");
      mutation.mutate({domain: "CAMPAIGN", action: vendorBoostRateAction, target_id: identity.target, reason, payload: terms.data});
    } catch (caught) {
      setError(caught instanceof Error ? caught.message : "Check the Boost rate terms.");
    }
  }}>
    <fieldset disabled={!permitted || !fresh || busy || Boolean(submitted)}>
      <legend>Request the next rate revision</legend>
      <p>Expected revision {expectedRevision}. Enter times in UTC and allow time for independent approval.</p>
      <div className="promotion-field-pair">
        <label>Rate availability<select value={state} required onChange={event => {setState(event.target.value);}}>
          <option value="">Choose availability</option><option value="AVAILABLE">Available</option><option value="PAUSED">Paused</option>
        </select></label>
        <label>Effective from (UTC)<input name="effective" type="datetime-local" step="0.001" required/></label>
      </div>
      {state === "AVAILABLE" && <div className="promotion-field-pair">
        <label>Price ({currency})<input name="price" inputMode="decimal" required/></label>
        <label>Expires at (UTC)<input name="expires" type="datetime-local" step="0.001" required/></label>
      </div>}
      <label>Evidence SHA-256<input name="evidence" required minLength={64} maxLength={64} autoComplete="off" spellCheck={false}/></label>
      <label>Verified reason<textarea name="reason" required minLength={8} maxLength={500}/></label>
      <Button type="submit" disabled={!state}>Request Boost rate approval</Button>
    </fieldset>
    {!permitted && <p>Communications publication permission is required to request a rate.</p>}
    {permitted && !fresh && <a href="/login?reauth=mfa">Refresh MFA to request a Boost rate</a>}
    {mutation.isPending && <p role="status">Submitting the exact rate terms…</p>}
    {error && <p role="alert">{error}</p>}
    {mutation.isError && submitted && <div>
      <p role="alert">{mutation.error.message}</p>
      <Button type="button" variant="secondary" disabled={!permitted || !fresh || busy} onClick={() => {if (!busy) mutation.mutate(submitted);}}>Retry the exact rate request</Button>
      <p><Link to="/operations">Check the change register</Link></p>
    </div>}
    {mutation.isSuccess && <p role="status">{mutation.data.status === "EXECUTED" ? "This exact rate request has been approved." : "Boost rate approval requested."} <Link to="/operations">Open the change register</Link></p>}
  </form>;
}
