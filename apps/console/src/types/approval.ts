// Types for the Epic 1.2 HITL (Human-in-the-Loop) approval center.
// Mirrors services/gateway/internal/enterprise/hitl.ApprovalRequest.

export type ApprovalStatus = 'pending' | 'approved' | 'rejected' | 'expired' | 'consumed';

export type ApprovalChannel = 'feishu' | 'wecom' | 'dingtalk' | 'console';

export interface ApprovalRequest {
  approval_id: string;
  tenant_id: string;
  department_id?: string | null;
  project_id: string;
  agent_id: string;
  intent_id?: string | null;
  amount_base_units: number;
  asset: string;
  status: ApprovalStatus;
  trigger_reason: string;
  channel?: ApprovalChannel | null;
  card_msg_id?: string | null;
  decided_by?: string | null;
  decided_at?: number | null;
  rejection_reason?: string | null;
  expires_at: number;
  created_at: number;
  updated_at: number;
  metadata?: Record<string, unknown>;
}
