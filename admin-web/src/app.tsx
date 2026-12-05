import { lazy, Suspense } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, LockKeyhole, ShieldX } from "lucide-react";
import { Navigate, Route, Routes, useLocation } from "react-router";

import { APIError, getSession, setCountry } from "./api/client";
import { AppShell } from "./components/app-shell";
import { StatePanel } from "./components/state-panel";
import { WorkspacePage } from "./pages/workspace-page";

const AuditPage = lazy(() => import("./pages/audit-page").then((module) => ({default: module.AuditPage})));
const CMSPage = lazy(() => import("./pages/cms-page").then((module) => ({default: module.CMSPage})));
const GovernancePage = lazy(() => import("./pages/governance-page").then((module) => ({default: module.GovernancePage})));
const FranchisePage = lazy(() => import("./pages/franchise-page").then((module) => ({default: module.FranchisePage})));
const RetainedReturnsPage=lazy(()=>import("./pages/retained-returns-page").then(module=>({default:module.RetainedReturnsPage})));
const SettlementsPage = lazy(() => import("./pages/settlements-page").then((module) => ({default: module.SettlementsPage})));
const SupplierPoliciesPage = lazy(() => import("./pages/supplier-policies-page").then((module) => ({default: module.SupplierPoliciesPage})));
const DeliveryPolicyPage = lazy(() => import("./pages/delivery-policy-page").then((module) => ({default: module.DeliveryPolicyPage})));
const ClassifiedAreasPage = lazy(() => import("./pages/classified-areas-page").then((module) => ({default: module.ClassifiedAreasPage})));
const OrganizationPage = lazy(() => import("./pages/organization-page").then((module) => ({default: module.OrganizationPage})));
const AccessPage = lazy(() => import("./pages/access-page").then((module) => ({default: module.AccessPage})));
const ParticipantsPage = lazy(() => import("./pages/participants-page").then((module) => ({default: module.ParticipantsPage})));
const VendorBankReplacementsPage = lazy(() => import("./pages/vendor-bank-replacements-page").then((module) => ({default: module.VendorBankReplacementsPage})));
const ServiceAreasPage = lazy(() => import("./pages/service-areas-page").then((module) => ({default: module.ServiceAreasPage})));
const AudiencesPage = lazy(() => import("./pages/audiences-page").then((module) => ({default: module.AudiencesPage})));
const AdvertisingPage = lazy(() => import("./pages/advertising-page").then((module) => ({default: module.AdvertisingPage})));
const DataErasurePage = lazy(() => import("./pages/data-erasure-page").then((module) => ({default: module.DataErasurePage})));
const RewardPoliciesPage = lazy(() => import("./pages/reward-policies-page").then((module) => ({default: module.RewardPoliciesPage})));
const FacilitiesPage = lazy(() => import("./pages/facilities-page").then((module) => ({default: module.FacilitiesPage})));
const OperationsPage = lazy(() => import("./pages/operations-page").then((module) => ({default: module.OperationsPage})));
const PromotionsPage = lazy(() => import("./pages/promotions-page").then((module) => ({default: module.PromotionsPage})));
const ReportsPage = lazy(() => import("./pages/reports-page").then((module) => ({default: module.ReportsPage})));
const ReportDetailPage = lazy(() => import("./pages/report-detail-page").then((module) => ({default: module.ReportDetailPage})));
const SupportPage = lazy(() => import("./pages/support-page").then((module) => ({default: module.SupportPage})));
const EmailDeliveriesPage = lazy(() => import("./pages/email-deliveries-page").then((module) => ({default: module.EmailDeliveriesPage})));
const BroadcastsPage = lazy(() => import("./pages/broadcasts-page").then((module) => ({default: module.BroadcastsPage})));
const OrderEmailTemplatesPage = lazy(() => import("./pages/order-email-templates-page").then((module) => ({default: module.OrderEmailTemplatesPage})));

export function App() {
  const location = useLocation();
  if (location.pathname === "/login" || location.pathname === "/login/") {
    return <AdminSignInPage search={location.search} />;
  }
  return <AdminWorkspace />;
}

function AdminWorkspace() {
  const queryClient = useQueryClient();
  const sessionQuery = useQuery({
    queryKey: ["admin", "session"],
    queryFn: ({signal}) => getSession(signal),
    staleTime: 30_000,
    retry: (attempt, error) => !(error instanceof APIError && error.status < 500) && attempt < 2,
  });
  const countryMutation = useMutation({
    mutationFn: async (country: string) => {
      if (!sessionQuery.data) throw new Error("Session unavailable");
      await setCountry(country, sessionQuery.data.csrf_token);
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({queryKey: ["admin"]});
    },
  });

  if (sessionQuery.isPending) return <SessionLoading />;
  if (sessionQuery.isError) return <SessionError error={sessionQuery.error} retry={() => void sessionQuery.refetch()} />;

  return (
    <Suspense fallback={<RouteLoading />}>
      <Routes>
        <Route element={<AppShell session={sessionQuery.data} countryChanging={countryMutation.isPending} onCountryChange={(country) => { countryMutation.mutate(country); }} />}>
          <Route index element={<WorkspacePage />} />
          <Route path="operations" element={<OperationsPage />} />
          <Route path="promotions" element={<PromotionsPage />} />
          <Route path="governance" element={<GovernancePage />} />
          <Route path="franchise" element={<FranchisePage />} />
          <Route path="franchise/retained-returns" element={<RetainedReturnsPage/>}/>
          <Route path="settlements" element={<SettlementsPage />} />
          <Route path="settlements/supplier-policies" element={<SupplierPoliciesPage />} />
          <Route path="settlements/delivery-policy" element={<DeliveryPolicyPage />} />
          <Route path="classified-areas" element={<ClassifiedAreasPage />} />
          <Route path="organization" element={<OrganizationPage />} />
          <Route path="access" element={<AccessPage />} />
          <Route path="participants" element={<ParticipantsPage />} />
          <Route path="vendor-bank-replacements" element={<VendorBankReplacementsPage />} />
          <Route path="organization/service-areas" element={<ServiceAreasPage />} />
          <Route path="audiences" element={<AudiencesPage />} />
          <Route path="advertising" element={<AdvertisingPage />} />
          <Route path="data-erasure" element={<DataErasurePage />} />
          <Route path="reward-programs" element={<RewardPoliciesPage />} />
          <Route path="organization/facilities" element={<FacilitiesPage />} />
          <Route path="reports" element={<ReportsPage />} />
          <Route path="reports/:reportId" element={<ReportDetailPage />} />
          <Route path="support" element={<SupportPage />} />
          <Route path="support/email-deliveries" element={<EmailDeliveriesPage />} />
          <Route path="support/email-templates" element={<OrderEmailTemplatesPage />} />
          <Route path="support/broadcasts" element={<BroadcastsPage />} />
          <Route path="cms" element={<CMSPage />} />
          <Route path="audit" element={<AuditPage />} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </Suspense>
  );
}

function RouteLoading() {
  return <main className="session-gate" aria-busy="true"><p role="status">Loading secure workspace…</p></main>;
}

function SessionLoading() {
  return (
    <main className="session-gate" aria-busy="true">
      <div className="gate-brand"><span className="brand-mark">P4</span><strong>Planext4u Administration</strong></div>
      <div className="gate-skeleton" role="status"><span /><span /><span /><p>Verifying your secure administrator session…</p></div>
    </main>
  );
}

function SessionError({error, retry}: {error: Error; retry: () => void}) {
  if (error instanceof APIError && error.status === 401) {
    return <GateState icon={LockKeyhole} title="Administrator sign-in required" message={error.message} linkLabel="Go to secure sign-in" link="/login" />;
  }
  if (error instanceof APIError && error.code === "ADMIN_MFA_REQUIRED") {
    return <GateState icon={ShieldX} title="Multi-factor verification required" message="Complete multi-factor authentication before opening the administration workspace." linkLabel="Verify identity" link="/login?reauth=mfa" />;
  }
  if (error instanceof APIError && (error.code === "ADMIN_PERMISSION_FORBIDDEN" || error.code === "ADMIN_ROLE_FORBIDDEN")) {
    return <GateState icon={ShieldX} title="Administrator access required" message={error.message} linkLabel="Go to secure sign-in" link="/login" />;
  }
  return (
    <main className="session-gate">
      <div className="gate-brand"><span className="brand-mark">P4</span><strong>Planext4u Administration</strong></div>
      <StatePanel icon={AlertTriangle} tone="danger" title="Administration service unavailable" message={error instanceof APIError ? `${error.message} Reference: ${error.correlationID}` : "Check your connection and try again."} actionLabel="Try again" onAction={retry} />
    </main>
  );
}

function AdminSignInPage({search}: {search: string}) {
  const query = new URLSearchParams(search);
  const issue = query.get("issue");
  const reauthenticate = query.get("reauth") === "mfa" || issue === "mfa";
  let message = "Continue to your organization's identity provider to verify your administrator account.";
  switch (issue) {
    case "unavailable":
      message = "Administrator sign-in is unavailable. Try again or contact your workspace administrator.";
      break;
    case "denied":
      message = "This account does not have access to the administration workspace.";
      break;
    case "mfa":
      message = "Complete a fresh multi-factor verification with your identity provider.";
      break;
    case "failed":
      message = "The sign-in request expired or could not be verified. Start again.";
      break;
  }
  return (
    <GateState
      icon={LockKeyhole}
      title={reauthenticate ? "Verify your identity" : "Sign in to Planext4u Administration"}
      message={message}
      linkLabel="Continue to identity provider"
      link="/admin/api/v1/auth/login"
    />
  );
}

function GateState({icon: Icon, title, message, linkLabel, link}: {icon: typeof LockKeyhole; title: string; message: string; linkLabel: string; link: string}) {
  return (
    <main className="session-gate">
      <div className="gate-brand"><span className="brand-mark">P4</span><strong>Planext4u Administration</strong></div>
      <section className="gate-card">
        <span className="gate-icon"><Icon aria-hidden="true" /></span>
        <p className="eyebrow">Protected workspace</p>
        <h1>{title}</h1>
        <p>{message}</p>
        <a className="button-link" href={link}>{linkLabel}</a>
        <small>Sessions use a secure, HTTP-only cookie and are never stored in browser storage.</small>
      </section>
    </main>
  );
}
