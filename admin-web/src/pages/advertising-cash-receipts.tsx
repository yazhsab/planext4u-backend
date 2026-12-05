import {useEffect, useId, useRef, useState} from "react";
import {useQuery, useQueryClient} from "@tanstack/react-query";
import {Link} from "react-router";
import {
  advertisingCashAdjustmentAction, advertisingCashAdjustmentEvidence, advertisingCashOperationEvidence,
  advertisingCashReceiptAction, advertisingCashReceiptTarget, advertisingCashReferencePattern,
  advertisingCashNettingAction, advertisingCashNettingEvidence, getAdvertisingNettingHistory, type NettingDirection,
  advertisingZeroCashAction,advertisingZeroCashTarget,advertisingZeroCashEvidence,
  advertisingSplitCreditAction,advertisingSplitCreditTarget,advertisingSplitCreditEvidence,
  advertisingSplitDebitAction,advertisingSplitDebitEvidence,
  getAdvertisingCashAdjustments, getAdvertisingCashReceipts, type AdvertisingCashEntry, type AdvertisingCashReceipt,
} from "../api/advertising";
import {APIError, submitOperation, type AdminOperationInput, type AdminSession} from "../api/client";
import {Button} from "../components/button";
import {allows, field} from "../components/governed-form";
import {AdvertisingGeographicRevenue} from "./advertising-geography";

export function AdvertisingCashReceipts({session}: {session: AdminSession}) {
  const [cursors, setCursors] = useState([""]);
  const [selected, setSelected] = useState("");
  const [adjustmentPending, setAdjustmentPending] = useState(false);
  const [geographySelected,setGeographySelected]=useState("");
  const [geographyPending,setGeographyPending]=useState(false);
  const [nettingSelected,setNettingSelected]=useState("");
  const [nettingPending,setNettingPending]=useState(false);
  const locked=adjustmentPending||geographyPending||nettingPending;
  const before = cursors.at(-1) ?? "";
  const allowed = allows(session, "PROGRAM_SETUP", "READ");
  const query = useQuery({
    queryKey: ["admin", "advertising", "cash-receipts", session.subject_id, session.selected_country, before],
    queryFn: ({signal}) => getAdvertisingCashReceipts(before, signal),
    enabled: allowed,
    retry: false,
  });
  const routeAbsent = query.error instanceof APIError && query.error.status === 404;
  const current = query.isError ? undefined : query.data;
  const next = current?.next_before_change_id;
  const hasAdjustments = current?.adjustments_configured !== undefined ||
    current?.items.some(item => item.adjusted_amount_minor !== undefined || item.net_amount_minor !== undefined) === true;
  const selectedReceipt = current?.items.find(item => item.change_id === selected);

  if (!allowed) return <section className="panel management-section" aria-labelledby="advertising-cash-receipts-title">
    <h2 id="advertising-cash-receipts-title">Reconciled cash receipts</h2>
    <p>Cash receipt access is restricted for this role.</p>
  </section>;
  return <section className="panel management-section" aria-labelledby="advertising-cash-receipts-title">
    <div className="section-heading">
      <div><h2 id="advertising-cash-receipts-title">Reconciled cash receipts</h2>
        <p>Recorded receipts match a finalized provider remittance to a settled bank credit. These amounts are tracked separately from advertising estimates.</p></div>
      {!routeAbsent && <Button variant="secondary" disabled={query.isFetching||locked} onClick={() => {void query.refetch();}}>Refresh cash receipts</Button>}
    </div>
    {query.isPending && <p role="status">Loading reconciled cash receipts…</p>}
    {routeAbsent && <p role="status">Cash receipt reconciliation is unavailable in this environment.</p>}
    {query.isError && !routeAbsent && <p role="alert">Cash receipts could not be verified. Refresh to check again.</p>}
    {current && !current.configured && <p role="status">Cash receipt reconciliation is unavailable for {session.selected_country}.</p>}
    {current && (current.items.length ? <CashReceiptTable items={current.items} adjustments={hasAdjustments}
      selected={selected} locked={locked} onSelect={id=>{setNettingSelected("");setGeographySelected("");setSelected(id);}} geographySelected={geographySelected} onGeography={id=>{setNettingSelected("");setSelected("");setGeographySelected(id);}}
      nettingAvailable={current.netting_history_available===true} nettingSelected={nettingSelected} onNetting={id=>{setSelected("");setGeographySelected("");setNettingSelected(id);}}/> : <p>No reconciled cash receipts on this page.</p>)}
    {(before || next) && <div className="pagination">
      <Button variant="secondary" disabled={!before || query.isFetching || locked} onClick={() => {setNettingSelected("");setSelected("");setGeographySelected("");setCursors(old => old.slice(0, -1));}}>Previous cash receipts</Button>
      <Button variant="secondary" disabled={!next || cursors.includes(next) || query.isFetching || locked} onClick={() => {if (next) {setNettingSelected("");setSelected("");setGeographySelected("");setCursors(old => [...old, next]);}}}>Older cash receipts</Button>
    </div>}
    {selected && <CashAdjustmentHistory key={selected} session={session} originalChangeID={selected}
      receipt={hasAdjustments ? selectedReceipt : undefined} configured={current?.adjustments_configured === true}
      pending={adjustmentPending} onPending={setAdjustmentPending}/>}
    {geographySelected&&(geographyPending||current?.items.some(item=>item.change_id===geographySelected)===true)&&<AdvertisingGeographicRevenue key={`${session.subject_id}:${session.selected_country}:${geographySelected}`} session={session} original={geographySelected} onPending={setGeographyPending}/>}
    {nettingSelected&&current?.items.some(item=>item.change_id===nettingSelected)===true&&<NettingHistory key={nettingSelected} session={session} receipt={nettingSelected}/>}
    <CashReconciliationForm session={session} configured={current?.configured === true}/>
    <CashReconciliationForm session={session} configured={current?.netting_configured === true} netting onPending={setNettingPending}/>
  </section>;
}

function CashReceiptTable({items, adjustments, selected, locked, onSelect,geographySelected,onGeography,nettingAvailable,nettingSelected,onNetting}: {
  items: AdvertisingCashReceipt[]; adjustments: boolean; selected: string; locked: boolean; onSelect: (id: string) => void;
  geographySelected:string;onGeography:(id:string)=>void;
  nettingAvailable:boolean;nettingSelected:string;onNetting:(id:string)=>void;
}) {
  const netting = items.some(item => item.netted_in_amount_minor !== undefined && item.netted_in_amount_minor !== "0");
  return <div className="table-scroll cash-receipts-scroll" tabIndex={0} aria-label="Scrollable advertising cash receipts table">
    <table className="reports-table cash-receipts-table" aria-label="Reconciled advertising cash receipts">
      <thead><tr><th scope="col">Receipt</th><th scope="col">Provider</th><th scope="col">Cash received</th>
        {netting && <><th scope="col">Recovered from prior receipts</th><th scope="col">Gross accounting basis</th></>}
        {adjustments && <><th scope="col">Corrections</th><th scope="col">Remaining accounting balance</th></>}
        <th scope="col">Remittance finalized</th><th scope="col">Bank credit settled</th><th scope="col">Reconciliation recorded</th></tr></thead>
      <tbody>{items.map(item => <tr key={item.id}>
        <th scope="row"><span className="cash-cell-label" aria-hidden="true">Receipt</span><code>{item.id}</code>{item.id !== item.change_id && <><br/><small>Operation <code>{item.change_id}</code></small></>}
          {adjustments && <div className="advertising-cash-adjustment-link"><Button variant="secondary" disabled={locked}
            aria-expanded={selected === item.change_id} aria-controls={selected === item.change_id ? "advertising-cash-adjustment-history" : undefined}
            onClick={() => {onSelect(selected === item.change_id ? "" : item.change_id);}}>
            {selected === item.change_id ? "Hide debit history" : "View debit history"}
          </Button></div>}
          <div><Button variant="secondary" disabled={locked} aria-expanded={geographySelected===item.change_id} onClick={()=>{onGeography(geographySelected===item.change_id?"":item.change_id);}}>View geographic allocations</Button></div>
          {nettingAvailable&&<div><Button variant="secondary" disabled={locked} aria-expanded={nettingSelected===item.change_id} onClick={()=>{onNetting(nettingSelected===item.change_id?"":item.change_id);}}>View netting history</Button></div>}
        </th>
        <td><span className="cash-cell-label" aria-hidden="true">Provider</span><span>{item.provider}</span></td>
        <td><span className="cash-cell-label" aria-hidden="true">Cash received</span><span>{displayCash(item.amount_minor, item.currency)}</span></td>
        {netting && <><td><span className="cash-cell-label" aria-hidden="true">Recovered from prior receipts</span><span>{item.netted_in_amount_minor === undefined ? "Unavailable" : displayCash(item.netted_in_amount_minor, item.currency)}</span></td>
          <td><span className="cash-cell-label" aria-hidden="true">Gross accounting basis</span><span>{item.gross_amount_minor === undefined ? "Unavailable" : displayCash(item.gross_amount_minor, item.currency)}</span></td></>}
        {adjustments && <><td><span className="cash-cell-label" aria-hidden="true">Corrections</span><span>{item.adjusted_amount_minor === undefined ? "Unavailable" : displayCash(item.adjusted_amount_minor, item.currency)}</span></td>
          <td><span className="cash-cell-label" aria-hidden="true">Remaining accounting balance</span><span>{item.net_amount_minor === undefined ? "Unavailable" : displayCash(item.net_amount_minor, item.currency)}</span></td></>}
        <CashDates item={item}/>
      </tr>)}</tbody>
    </table>
  </div>;
}

function CashAdjustmentHistory({session, originalChangeID, receipt, configured, pending, onPending}: {
  session: AdminSession; originalChangeID: string; receipt?: AdvertisingCashReceipt; configured: boolean;
  pending: boolean; onPending: (pending: boolean) => void;
}) {
  const heading = useRef<HTMLHeadingElement>(null);
  const [cursors, setCursors] = useState([""]);
  const before = cursors.at(-1) ?? "";
  const query = useQuery({
    queryKey: ["admin", "advertising", "cash-adjustments", session.subject_id, session.selected_country, originalChangeID, before],
    queryFn: ({signal}) => getAdvertisingCashAdjustments(originalChangeID, before, signal),
    enabled: receipt !== undefined,
    retry: false,
  });
  const current = query.isError ? undefined : query.data;
  const next = current?.next_before_change_id;
  const missing = query.error instanceof APIError && query.error.status === 404;
  useEffect(() => {heading.current?.focus();}, []);

  return <section className="advertising-cash-adjustment-history" id="advertising-cash-adjustment-history"
    aria-labelledby="advertising-cash-adjustment-heading" hidden={!receipt && !pending}>
    <h3 id="advertising-cash-adjustment-heading" ref={heading} tabIndex={-1}>Cash debit adjustments</h3>
    {receipt && <>
      <p>Original receipt <code>{originalChangeID}</code></p>
      <p>Recorded debits reduce this receipt’s net cash. The original receipt and its history are retained.</p>
      {query.isPending && <p role="status">Loading reconciled cash debits…</p>}
      {missing && <p role="status">Cash debit history is unavailable for this receipt.</p>}
      {query.isError && !missing && <p role="alert">Cash debit history could not be verified. Refresh to check again.</p>}
      {!missing && <Button variant="secondary" disabled={query.isFetching} onClick={() => {void query.refetch();}}>Refresh cash debits</Button>}
      {current && (current.items.length ? <div className="table-scroll" tabIndex={0} aria-label="Scrollable advertising cash debits table">
        <table className="reports-table" aria-label="Reconciled advertising cash debits">
          <thead><tr><th scope="col">Adjustment</th><th scope="col">Provider</th><th scope="col">Cash debited</th>
            <th scope="col">Adjustment finalized</th><th scope="col">Bank debit settled</th><th scope="col">Reconciliation recorded</th></tr></thead>
          <tbody>{current.items.map(item => <tr key={item.id}>
            <th scope="row"><code>{item.id}</code></th><td>{item.provider}</td><td>{displayCash(item.amount_minor, item.currency)}</td><CashDates item={item}/>
          </tr>)}</tbody>
        </table>
      </div> : <p>No reconciled cash debits on this page.</p>)}
      {(before || next) && <div className="pagination">
        <Button variant="secondary" disabled={!before || query.isFetching || pending} onClick={() => {setCursors(old => old.slice(0, -1));}}>Previous cash debits</Button>
        <Button variant="secondary" disabled={!next || cursors.includes(next) || query.isFetching || pending} onClick={() => {if (next) setCursors(old => [...old, next]);}}>Older cash debits</Button>
      </div>}
      {!configured && !missing && <p>New cash debit requests are unavailable in this country.</p>}
      {configured && receipt.net_amount_minor === "0" && <p>This receipt has no remaining net cash to adjust.</p>}
    </>}
    <CashReconciliationForm session={session} configured={configured && receipt !== undefined && receipt.net_amount_minor !== "0" && current !== undefined}
      originalChangeID={originalChangeID} onPending={onPending}/>
  </section>;
}

export const cashDateFormat = new Intl.DateTimeFormat("en-IN", {
  timeZone: "Asia/Kolkata", year: "numeric", month: "short", day: "2-digit",
  hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23", timeZoneName: "short",
});

function CashDates({item}: {item: AdvertisingCashEntry}) {
  return <>{[item.finalized_at, item.settled_at, item.recorded_at].map((value, index) => <td key={index}>
    <span className="cash-cell-label" aria-hidden="true">{["Remittance finalized", "Bank credit settled", "Reconciliation recorded"][index]}</span>
    <time dateTime={value}>{cashDateFormat.format(new Date(value))}</time>
  </td>)}</>;
}

export function displayCash(minor: string, currency: string): string {
  const format = new Intl.NumberFormat("en", {style: "currency", currency, currencyDisplay: "code"});
  const digits = format.resolvedOptions().maximumFractionDigits ?? 0;
  const amount = BigInt(minor), divisor = 10n ** BigInt(digits);
  const fraction = (amount % divisor).toString().padStart(digits, "0");
  return format.formatToParts(amount / divisor).map(part => part.type === "fraction" ? fraction : part.value).join("");
}

type CashRequest = {input: AdminOperationInput; correlationID: string};
const receiptReferences = [["remittance_reference", "Provider remittance reference"], ["bank_movement_reference", "Bank movement reference"]] as const;
const adjustmentReferences = [["publisher_adjustment_reference", "Publisher adjustment reference"], ["bank_debit_reference", "Bank debit reference"]] as const;
const nettingReferences = [["remittance_reference", "Netted publisher remittance reference"], ["bank_movement_reference", "Settled bank credit reference"]] as const;
const zeroCashReferences=[["publisher_settlement_reference","Zero-cash publisher settlement reference"],["account_confirmation_reference","Independent no-transfer confirmation reference"]] as const;

const splitCreditReferences=[["publisher_remittance_reference","Split publisher remittance reference"],["account_confirmation_reference","Complete bank-credit confirmation reference"]] as const;

export function CashReconciliationForm({session, configured, originalChangeID, onPending,netting=false,zeroCash=false,splitCredits=false,splitDebit=false}: {
  session: AdminSession; configured: boolean; originalChangeID?: string; onPending?: (pending: boolean) => void;netting?:boolean;zeroCash?:boolean;splitCredits?:boolean;splitDebit?:boolean;
}) {
  const cache = useQueryClient();
  const form = useRef<HTMLFormElement>(null);
  const inFlight = useRef(false);
  const [pending, setPending] = useState<CashRequest | null>(null);
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState("");
  const [error, setError] = useState("");
  const permitted = allows(session, "PROGRAM_SETUP", "PUBLISH");
  const fresh = session.assurance.fresh_auth && session.assurance.mfa_satisfied;
  const canSubmit = (configured || pending !== null) && permitted && fresh && !busy && !done;
  const references = originalChangeID ? adjustmentReferences : splitCredits?splitCreditReferences:zeroCash?zeroCashReferences: netting ? nettingReferences : receiptReferences;
  const requestName=splitDebit?"split-credit debit":originalChangeID?"cash debit":splitCredits?"split-credit settlement":zeroCash?"zero-cash settlement":netting?"netting":"reconciliation";

  async function submit(data: FormData) {
    if (!canSubmit || inFlight.current) return;
    setError("");
    let request = pending;
    if (!request) {
      const payload = Object.fromEntries(references.map(([name]) => [name, field(data, name)]));
      const reason = field(data, "reason");
      if (!Object.values(payload).every(value => advertisingCashReferencePattern.test(value))) {
        setError("Enter both exact reference IDs using letters, numbers, periods, underscores, colons or hyphens.");
        return;
      }
      if (reason.length < 8 || reason.length > 500) {
        setError("Enter an approval reason between 8 and 500 characters.");
        return;
      }
      request = {
        input: {domain: "POLICY", action: splitDebit ? advertisingSplitDebitAction : originalChangeID ? advertisingCashAdjustmentAction : splitCredits?advertisingSplitCreditAction:zeroCash?advertisingZeroCashAction:netting ? advertisingCashNettingAction : advertisingCashReceiptAction,
          target_id: originalChangeID ?? (splitCredits?advertisingSplitCreditTarget:zeroCash?advertisingZeroCashTarget:advertisingCashReceiptTarget), reason, payload},
        correlationID: `admin-web-${crypto.randomUUID()}`,
      };
      setPending(request);
      onPending?.(true);
    }
    inFlight.current = true;
    setBusy(true);
    try {
      const change = await submitOperation(request.input, session.csrf_token, request.correlationID);
      const {command} = change, {input} = request;
      const evidence: Record<string, unknown> | undefined = (splitDebit ? advertisingSplitDebitEvidence : originalChangeID ? advertisingCashAdjustmentEvidence : splitCredits?advertisingSplitCreditEvidence:zeroCash?advertisingZeroCashEvidence:netting ? advertisingCashNettingEvidence : advertisingCashOperationEvidence)
        .safeParse(command.payload).data;
      if (change.country !== session.selected_country || change.requested_by !== session.subject_id || change.risk !== "HIGH" ||
        command.domain !== input.domain || command.action !== input.action || command.target_id !== input.target_id ||
        command.correlation_id !== request.correlationID || command.reason !== input.reason ||
        !evidence || !Object.entries(input.payload).every(([name, value]) => evidence[name] === value)) {
        setError("The response could not be matched to this request. Check Operations or retry the original request.");
        return;
      }
      setDone(change.status === "PENDING_APPROVAL"
        ? `${splitDebit ? "Split-credit debit" : originalChangeID ? "Cash debit adjustment" : splitCredits?"Split-credit settlement":zeroCash?"Zero-cash settlement":netting ? "Netting" : "Reconciliation"} requested. A different authorized administrator must approve it.`
        : "This request already has a decision. Review its status in Operations.");
      onPending?.(false);
      void cache.invalidateQueries({queryKey: ["admin", "operations"]});
    } catch (caught) {
      if (!pending && caught instanceof APIError && [400, 401, 403, 404, 409, 422].includes(caught.status)) {
        setPending(null);
        onPending?.(false);
        setError(originalChangeID && caught.code === "ADVERTISING_CASH_ALREADY_RECONCILED"
          ? "These sources have already been reconciled. Refresh the receipt and review its debit history."
          : `The ${requestName} request was rejected. Check your permissions and the two references.`);
      } else {
        setError("The request outcome could not be confirmed. Check Operations or retry the original request.");
      }
    } finally {
      inFlight.current = false;
      setBusy(false);
    }
  }

  if (!configured && !pending) return null;
  return <form ref={form} className="franchise-form advertising-cash-form"
    aria-label={splitDebit ? "Request split-credit advertising debit" : originalChangeID ? "Request advertising cash debit adjustment" : splitCredits?"Request split-credit advertising settlement":zeroCash?"Request zero-cash advertising settlement":netting ? "Request advertising cash netting" : "Request advertising cash reconciliation"} onSubmit={event => {
    event.preventDefault();
    void submit(new FormData(event.currentTarget));
  }}>
    <h3>{splitDebit ? "Record a physical split-credit debit" : originalChangeID ? "Request a cash debit adjustment" : splitCredits?"Reconcile a split-credit settlement":zeroCash?"Reconcile a no-transfer settlement":netting ? "Reconcile a netted deposit" : "Request cash reconciliation"}</h3>
    <p>{splitDebit ? "Enter the finalized publisher adjustment and settled bank debit references. Independent approval verifies the actual original bank credit and its available amount before recording the physical correction."
      : originalChangeID ? "Enter the finalized publisher adjustment and settled bank debit references for this receipt. Independent approval is required to record the debit."
      : splitCredits?"Use this when one publisher remittance is paid through multiple bank credits. Approval verifies the complete transfer inventory, every actual bank credit and any prior corrections. A different administrator must approve the request.":zeroCash?"Use this when prior corrections fully offset the publisher's earnings. Approval verifies the final settlement and an independent no-transfer confirmation. No bank deposit or debit is recorded.":netting ? "Use this when the publisher recovered prior corrections from a later deposit. The service verifies gross earnings, every prior correction and the actual bank credit. A separate administrator must approve the request."
      : "Enter only the two reference IDs. The service checks the configured provider and bank sources. Independent approval is required to record a receipt."}</p>
    <fieldset disabled={!canSubmit || pending !== null}>
      <legend>Evidence references</legend>
      {references.map(([name, label]) => <label key={name}>{label}<input name={name} required maxLength={128} autoComplete="off" spellCheck={false}/></label>)}
      <label>Approval reason<textarea name="reason" required minLength={8} maxLength={500}/></label>
    </fieldset>
    {(!originalChangeID&&!netting&&!zeroCash&&!splitCredits) || !done ? <Button type="submit" disabled={!canSubmit}>{busy ? "Submitting…" : pending && !done
      ? `Retry original ${requestName} request`
      : splitDebit ? "Request split-credit debit approval" : originalChangeID ? "Request cash debit approval" : splitCredits?"Request split-credit approval":zeroCash?"Request zero-cash approval":netting ? "Request netting approval" : "Request reconciliation approval"}</Button> :
      <Button type="button" variant="secondary" className="transition-none" disabled={!configured || !permitted || !fresh} onClick={() => {
        form.current?.reset(); setDone(""); setPending(null);
      }}>Start another {requestName} request</Button>}
    {!permitted ? <p>Your permissions allow viewing {originalChangeID ? "debit history" : "receipts"}.</p> : !fresh &&
      <Link to="/login?reauth=mfa">Refresh MFA to request {splitDebit ? "a split-credit debit" : originalChangeID ? "a cash debit" : requestName}</Link>}
    {error && <p role="alert">{error} {pending && <Link to="/operations">Review privileged operations</Link>}</p>}
    {done && <p role="status">{done} <Link to="/operations">Review privileged operations</Link></p>}
  </form>;
}

export function NettingHistory({session,receipt}:{session:AdminSession;receipt:string}) {
  const title=useId();
  const [direction,setDirection]=useState<NettingDirection>("INCOMING");
  const [cursors,setCursors]=useState([""]);
  const before=cursors.at(-1)??"";
  const query=useQuery({queryKey:["admin","advertising","netting-history",session.subject_id,session.selected_country,receipt,direction,before],queryFn:({signal})=>getAdvertisingNettingHistory(receipt,direction,before,signal),retry:false});
  const current=query.isError?undefined:query.data;
  const next=current?.next_before_id;
  return <section className="advertising-netting-history" aria-labelledby={title}>
    <h3 id={title}>Netting history</h3>
    <p>Corrections recovered through later settlements are recorded separately from bank debits.</p>
    <label>History view<select value={direction} onChange={event=>{setDirection(event.target.value as NettingDirection);setCursors([""]);}}>
      <option value="INCOMING">Recovered by this settlement</option><option value="OUTGOING">Recovered later from this receipt</option>
    </select></label>
    {query.isPending&&<p role="status">Loading netting history…</p>}
    {query.isError&&<p role="alert">Netting history could not be verified. Refresh the receipt and try again.</p>}
    {current&&(current.items.length?<ol>{current.items.map(line=><li key={line.id}><dl>
      <div><dt>Recovered amount</dt><dd><strong>{displayCash(line.amount_minor,line.currency)}</strong></dd></div>
      <div><dt>Correction finalized</dt><dd><time dateTime={line.finalized_at}>{cashDateFormat.format(new Date(line.finalized_at))}</time></dd></div>
      <div className="netting-history-reference"><dt>Original receipt</dt><dd><code>{line.original_change_id}</code></dd></div>
      <div className="netting-history-reference"><dt>Later settlement</dt><dd><code>{line.netting_change_id}</code></dd></div>
      <div><dt>Settlement type</dt><dd>{line.settlement_kind==="ZERO_CASH_SETTLEMENT"?"No bank transfer":line.settlement_kind==="SPLIT_CREDIT_SETTLEMENT"?"Multiple bank credits with recovered corrections":"Bank deposit with recovered corrections"}</dd></div>
      <div><dt>Recorded</dt><dd><time dateTime={line.recorded_at}>{cashDateFormat.format(new Date(line.recorded_at))}</time></dd></div>
    </dl></li>)}</ol>:<p>No recorded corrections in this history view.</p>)}
    {(before||next)&&<div className="pagination"><Button variant="secondary" disabled={!before||query.isFetching} onClick={()=>{setCursors(old=>old.slice(0,-1));}}>Previous netting entries</Button>
      <Button variant="secondary" disabled={!next||cursors.includes(next)||query.isFetching} onClick={()=>{if(next)setCursors(old=>[...old,next]);}}>Older netting entries</Button></div>}
  </section>;
}
