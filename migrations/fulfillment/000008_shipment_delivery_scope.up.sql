SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.delivery_tasks ADD COLUMN shipment_id uuid;
ALTER TABLE fulfillment.delivery_tasks ADD CONSTRAINT product_shipment_only CHECK (shipment_id IS NULL OR order_type='PRODUCT');
ALTER TABLE fulfillment.conversations ADD COLUMN shipment_id uuid;
ALTER TABLE fulfillment.conversations DROP CONSTRAINT conversations_order_id_key;
CREATE UNIQUE INDEX fulfillment_legacy_conversation_idx ON fulfillment.conversations(tenant_id,country,order_id) WHERE shipment_id IS NULL;
CREATE UNIQUE INDEX fulfillment_shipment_conversation_idx ON fulfillment.conversations(tenant_id,country,order_id,shipment_id) WHERE shipment_id IS NOT NULL;
CREATE UNIQUE INDEX fulfillment_shipment_task_idx ON fulfillment.delivery_tasks(tenant_id,country,order_id,shipment_id) WHERE shipment_id IS NOT NULL;
RESET ROLE;
