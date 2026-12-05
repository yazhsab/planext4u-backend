import { renderOrderEmail } from "../api/order-email-templates";

export function OrderEmailPreview({subject, body}: {subject: string; body: string}) {
  return <div className="order-email-preview">
    <p><strong>Subject</strong> {renderOrderEmail(subject)}</p>
    <p className="order-email-body">{renderOrderEmail(body)}</p>
  </div>;
}
