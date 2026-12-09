<script setup lang="ts">
import { ref, computed, onMounted } from 'vue';
import { ElMessage, ElMessageBox } from 'element-plus';
import {
  CircleCheck,
  Clock,
  CircleClose,
  WarningFilled,
  Refresh,
  Lock
} from '@element-plus/icons-vue';
import { useTenantStore } from '@/stores/tenant';
import { approvalApi } from '@/api/client';
import type { ApprovalRequest, ApprovalStatus } from '@/types/approval';
import { t } from '@/i18n';

const tenantStore = useTenantStore();

const loading = ref(false);
const approvals = ref<ApprovalRequest[]>([]);
const totalCount = ref(0);
const activeTab = ref<'all' | ApprovalStatus>('pending');

async function loadApprovals() {
  const tenantId = tenantStore.currentTenantId;
  if (!tenantId) return;
  loading.value = true;
  try {
    const res = await approvalApi.getApprovals(tenantId, {
      status: activeTab.value === 'all' ? undefined : activeTab.value
    });
    approvals.value = res.approvals;
    totalCount.value = res.total;
  } catch (err: unknown) {
    const msg = err instanceof Error ? t(err.message) : t('加载审批列表失败');
    ElMessage.error(msg);
  } finally {
    loading.value = false;
  }
}

function switchTab(tab: 'all' | ApprovalStatus) {
  activeTab.value = tab;
  loadApprovals();
}

onMounted(() => {
  loadApprovals();
});

// ----------------------------------------------------------------------------
// Summary metrics (computed from the currently-loaded tab's rows; the
// "today" scoping mirrors design spec section 6's "统计概览卡片" intent)
// ----------------------------------------------------------------------------
const pendingCount = computed(() => approvals.value.filter((a) => a.status === 'pending').length);

const approvedAmountToday = computed(() => {
  const todayStart = new Date();
  todayStart.setHours(0, 0, 0, 0);
  const cutoff = todayStart.getTime() / 1000;
  const total = approvals.value
    .filter((a) => (a.status === 'approved' || a.status === 'consumed') && (a.decided_at || 0) >= cutoff)
    .reduce((acc, a) => acc + a.amount_base_units, 0);
  return tenantStore.formatCurrency(total, true);
});

const rejectedCountToday = computed(() => {
  const todayStart = new Date();
  todayStart.setHours(0, 0, 0, 0);
  const cutoff = todayStart.getTime() / 1000;
  return approvals.value.filter((a) => a.status === 'rejected' && (a.decided_at || 0) >= cutoff).length;
});

// ----------------------------------------------------------------------------
// Formatting helpers
// ----------------------------------------------------------------------------
function formatUnixTime(unixSeconds: number | null | undefined): string {
  if (!unixSeconds) return '-';
  const d = new Date(unixSeconds * 1000);
  return d.toLocaleString('zh-CN', {
    hour12: false,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit'
  });
}

function isExpiringSoon(approval: ApprovalRequest): boolean {
  if (approval.status !== 'pending') return false;
  const remaining = approval.expires_at - Math.floor(Date.now() / 1000);
  return remaining > 0 && remaining < 300; // < 5 minutes left
}

function statusTagType(status: ApprovalStatus): 'warning' | 'success' | 'danger' | 'info' {
  switch (status) {
    case 'pending':
      return 'warning';
    case 'approved':
    case 'consumed':
      return 'success';
    case 'rejected':
      return 'danger';
    case 'expired':
      return 'info';
    default:
      return 'info';
  }
}

function statusLabel(status: ApprovalStatus): string {
  switch (status) {
    case 'pending':
      return t('待审批');
    case 'approved':
      return t('已批准');
    case 'consumed':
      return t('已核销');
    case 'rejected':
      return t('已驳回');
    case 'expired':
      return t('已失效');
    default:
      return status;
  }
}

function channelLabel(channel: string | null | undefined): string {
  switch (channel) {
    case 'feishu':
      return t('飞书');
    case 'wecom':
      return t('企业微信');
    case 'dingtalk':
      return t('钉钉');
    case 'console':
      return t('控制台');
    default:
      return t('未指定');
  }
}

// ----------------------------------------------------------------------------
// Approve / Reject actions
// ----------------------------------------------------------------------------
const actionLoadingId = ref('');

async function handleApprove(approval: ApprovalRequest) {
  try {
    await ElMessageBox.confirm(
      `${t('确定要批准该笔')} ${tenantStore.formatCurrency(approval.amount_base_units, true)} ${t('的支付请求吗？批准后 Agent 将自动重放并放行该笔交易。')}`,
      t('批准放行确认'),
      { type: 'warning', confirmButtonText: t('确认批准'), cancelButtonText: t('取消') }
    );

    actionLoadingId.value = approval.approval_id;
    await approvalApi.approve(tenantStore.currentTenantId, approval.approval_id);
    ElMessage.success(t('审批单已批准，Agent 侧将自动重试放行'));
    await loadApprovals();
  } catch (err: unknown) {
    if (err !== 'cancel') {
      const msg = err instanceof Error ? t(err.message) : t('批准失败');
      ElMessage.error(msg);
    }
  } finally {
    actionLoadingId.value = '';
  }
}

async function handleReject(approval: ApprovalRequest) {
  try {
    const { value: reason } = await ElMessageBox.prompt(
      t('请填写驳回原因（将记录在审计流水中）'),
      t('驳回审批确认'),
      {
        type: 'warning',
        confirmButtonText: t('确认驳回'),
        cancelButtonText: t('取消'),
        inputPlaceholder: t('例如：超出本月预算规划，暂不批准'),
        inputValidator: (value: string) => {
          if (!value || !value.trim()) return t('驳回原因不能为空') as unknown as boolean;
          return true;
        }
      }
    );

    actionLoadingId.value = approval.approval_id;
    await approvalApi.reject(tenantStore.currentTenantId, approval.approval_id, undefined, reason.trim());
    ElMessage.success(t('审批单已驳回'));
    await loadApprovals();
  } catch (err: unknown) {
    if (err !== 'cancel') {
      const msg = err instanceof Error ? t(err.message) : t('驳回失败');
      ElMessage.error(msg);
    }
  } finally {
    actionLoadingId.value = '';
  }
}

// ----------------------------------------------------------------------------
// Detail drawer
// ----------------------------------------------------------------------------
const detailDrawerVisible = ref(false);
const activeApproval = ref<ApprovalRequest | null>(null);

function viewDetail(approval: ApprovalRequest) {
  activeApproval.value = approval;
  detailDrawerVisible.value = true;
}
</script>

<template>
  <div class="approvals-page" v-loading="loading">
    <!-- 1. Header Banner Card -->
    <el-card shadow="never" class="header-card">
      <div class="header-layout">
        <div class="header-left">
          <div class="header-icon-box">
            <el-icon><Lock /></el-icon>
          </div>
          <div class="header-titles">
            <div class="title-line">
              <h1 class="main-title">{{ t('人工审批中枢') }}</h1>
              <el-tag size="small" type="warning" effect="plain" class="scope-tag">
                {{ t('三级风控：小额放行 / 中额审批 / 超额硬顶') }}
              </el-tag>
            </div>
            <p class="sub-description">
              {{ t('中大额支付请求经飞书/企业微信/钉钉卡片推送人工审批，审批通过后 Agent 侧自动重放放行；每张审批单仅可核销一次') }}
            </p>
          </div>
        </div>

        <div class="header-actions">
          <el-button :icon="Refresh" :loading="loading" @click="loadApprovals">
            {{ t('刷新') }}
          </el-button>
        </div>
      </div>
    </el-card>

    <!-- 2. Metrics Statistics Grid -->
    <el-row :gutter="16" class="metrics-row">
      <el-col :xs="24" :sm="8">
        <el-card shadow="hover" class="metric-card">
          <div class="metric-inner">
            <div class="metric-text-group">
              <span class="metric-label">{{ t('待处理审批') }}</span>
              <div class="metric-val text-orange">
                {{ pendingCount }}
                <span class="metric-unit">{{ t('笔') }}</span>
              </div>
              <div class="metric-hint">{{ t('超过阈值的支付请求，等待人工决策') }}</div>
            </div>
            <div class="metric-icon-wrap color-orange">
              <el-icon><Clock /></el-icon>
            </div>
          </div>
        </el-card>
      </el-col>

      <el-col :xs="24" :sm="8">
        <el-card shadow="hover" class="metric-card">
          <div class="metric-inner">
            <div class="metric-text-group">
              <span class="metric-label">{{ t('今日已批准金额') }}</span>
              <div class="metric-val text-green">
                {{ approvedAmountToday }}
              </div>
              <div class="metric-hint">
                <span class="status-dot online"></span>
                {{ t('已批准并完成核销/待核销') }}
              </div>
            </div>
            <div class="metric-icon-wrap color-green">
              <el-icon><CircleCheck /></el-icon>
            </div>
          </div>
        </el-card>
      </el-col>

      <el-col :xs="24" :sm="8">
        <el-card shadow="hover" class="metric-card">
          <div class="metric-inner">
            <div class="metric-text-group">
              <span class="metric-label">{{ t('今日已驳回') }}</span>
              <div class="metric-val text-red">
                {{ rejectedCountToday }}
                <span class="metric-unit">{{ t('笔') }}</span>
              </div>
              <div class="metric-hint">{{ t('人工驳回，原因已记录审计流水') }}</div>
            </div>
            <div class="metric-icon-wrap color-red">
              <el-icon><CircleClose /></el-icon>
            </div>
          </div>
        </el-card>
      </el-col>
    </el-row>

    <!-- 3. Approvals Table Card -->
    <el-card shadow="never" class="table-card">
      <template #header>
        <div class="table-card-header">
          <el-tabs v-model="activeTab" @tab-change="switchTab as any">
            <el-tab-pane :label="t('待我审批')" name="pending" />
            <el-tab-pane :label="t('已批准')" name="approved" />
            <el-tab-pane :label="t('已驳回')" name="rejected" />
            <el-tab-pane :label="t('已失效')" name="expired" />
            <el-tab-pane :label="t('全部')" name="all" />
          </el-tabs>
        </div>
      </template>

      <el-table v-loading="loading" :data="approvals" stripe style="width: 100%">
        <el-table-column :label="t('审批单 ID')" min-width="160">
          <template #default="{ row }">
            <code class="code-id">{{ row.approval_id }}</code>
          </template>
        </el-table-column>

        <el-table-column :label="t('Agent / 项目')" min-width="180">
          <template #default="{ row }">
            <div>{{ row.agent_id }}</div>
            <div class="text-muted-sub">{{ row.project_id }}</div>
          </template>
        </el-table-column>

        <el-table-column :label="t('请求金额')" min-width="150">
          <template #default="{ row }">
            <span class="budget-amount">{{ tenantStore.formatCurrency(row.amount_base_units, true) }}</span>
          </template>
        </el-table-column>

        <el-table-column :label="t('触发原因')" min-width="150">
          <template #default="{ row }">
            <el-tag size="small" type="info" effect="plain">{{ row.trigger_reason }}</el-tag>
          </template>
        </el-table-column>

        <el-table-column :label="t('推送渠道')" width="110">
          <template #default="{ row }">
            {{ channelLabel(row.channel) }}
          </template>
        </el-table-column>

        <el-table-column :label="t('状态')" width="130">
          <template #default="{ row }">
            <el-tag :type="statusTagType(row.status)" size="small">
              <el-icon v-if="isExpiringSoon(row)" class="mr-1"><WarningFilled /></el-icon>
              {{ statusLabel(row.status) }}
            </el-tag>
          </template>
        </el-table-column>

        <el-table-column :label="t('创建时间')" min-width="170">
          <template #default="{ row }">
            {{ formatUnixTime(row.created_at) }}
          </template>
        </el-table-column>

        <el-table-column :label="t('操作')" width="220" fixed="right">
          <template #default="{ row }">
            <div class="actions-group">
              <el-button link type="primary" size="small" @click="viewDetail(row)">
                {{ t('详情') }}
              </el-button>
              <template v-if="row.status === 'pending'">
                <el-button
                  link
                  type="success"
                  size="small"
                  :loading="actionLoadingId === row.approval_id"
                  @click="handleApprove(row)"
                >
                  {{ t('批准') }}
                </el-button>
                <el-button
                  link
                  type="danger"
                  size="small"
                  :loading="actionLoadingId === row.approval_id"
                  @click="handleReject(row)"
                >
                  {{ t('驳回') }}
                </el-button>
              </template>
            </div>
          </template>
        </el-table-column>

        <template #empty>
          <el-empty :description="t('暂无审批记录')" />
        </template>
      </el-table>
    </el-card>

    <!-- 4. Detail Drawer -->
    <el-drawer v-model="detailDrawerVisible" :title="t('审批单详情')" size="420px">
      <div v-if="activeApproval" class="detail-drawer-body">
        <el-descriptions :column="1" border>
          <el-descriptions-item :label="t('审批单 ID')">
            <code>{{ activeApproval.approval_id }}</code>
          </el-descriptions-item>
          <el-descriptions-item :label="t('状态')">
            <el-tag :type="statusTagType(activeApproval.status)" size="small">
              {{ statusLabel(activeApproval.status) }}
            </el-tag>
          </el-descriptions-item>
          <el-descriptions-item :label="t('Agent ID')">{{ activeApproval.agent_id }}</el-descriptions-item>
          <el-descriptions-item :label="t('项目 ID')">{{ activeApproval.project_id }}</el-descriptions-item>
          <el-descriptions-item :label="t('部门 ID')">{{ activeApproval.department_id || '-' }}</el-descriptions-item>
          <el-descriptions-item :label="t('关联支付意图')">{{ activeApproval.intent_id || '-' }}</el-descriptions-item>
          <el-descriptions-item :label="t('请求金额')">
            {{ tenantStore.formatCurrency(activeApproval.amount_base_units, true) }}
          </el-descriptions-item>
          <el-descriptions-item :label="t('触发原因')">{{ activeApproval.trigger_reason }}</el-descriptions-item>
          <el-descriptions-item :label="t('推送渠道')">{{ channelLabel(activeApproval.channel) }}</el-descriptions-item>
          <el-descriptions-item :label="t('卡片消息 ID')">{{ activeApproval.card_msg_id || '-' }}</el-descriptions-item>
          <el-descriptions-item :label="t('决策人')">{{ activeApproval.decided_by || '-' }}</el-descriptions-item>
          <el-descriptions-item :label="t('决策时间')">{{ formatUnixTime(activeApproval.decided_at) }}</el-descriptions-item>
          <el-descriptions-item v-if="activeApproval.rejection_reason" :label="t('驳回原因')">
            {{ activeApproval.rejection_reason }}
          </el-descriptions-item>
          <el-descriptions-item :label="t('创建时间')">{{ formatUnixTime(activeApproval.created_at) }}</el-descriptions-item>
          <el-descriptions-item :label="t('过期时间')">{{ formatUnixTime(activeApproval.expires_at) }}</el-descriptions-item>
        </el-descriptions>

        <div v-if="activeApproval.status === 'pending'" class="drawer-actions">
          <el-button type="success" @click="handleApprove(activeApproval); detailDrawerVisible = false">
            {{ t('批准放行') }}
          </el-button>
          <el-button type="danger" @click="handleReject(activeApproval); detailDrawerVisible = false">
            {{ t('驳回') }}
          </el-button>
        </div>
      </div>
    </el-drawer>
  </div>
</template>

<style scoped>
.approvals-page {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.header-card :deep(.el-card__body) {
  padding: 20px 24px;
}

.header-layout {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
}

.header-left {
  display: flex;
  align-items: flex-start;
  gap: 16px;
}

.header-icon-box {
  width: 48px;
  height: 48px;
  border-radius: 12px;
  background: linear-gradient(135deg, #f59e0b, #d97706);
  display: flex;
  align-items: center;
  justify-content: center;
  color: #fff;
  font-size: 22px;
  flex-shrink: 0;
}

.title-line {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}

.main-title {
  font-size: 20px;
  font-weight: 600;
  margin: 0;
}

.sub-description {
  margin: 6px 0 0;
  color: var(--app-text-secondary, #64748b);
  font-size: 13px;
  max-width: 680px;
}

.header-actions {
  display: flex;
  gap: 8px;
}

.metrics-row {
  margin-top: 0;
}

.metric-card :deep(.el-card__body) {
  padding: 18px 20px;
}

.metric-inner {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
}

.metric-label {
  font-size: 13px;
  color: var(--app-text-secondary, #64748b);
}

.metric-val {
  font-size: 24px;
  font-weight: 700;
  margin-top: 4px;
}

.metric-unit {
  font-size: 13px;
  font-weight: 400;
  margin-left: 4px;
  color: var(--app-text-secondary, #64748b);
}

.metric-hint {
  font-size: 12px;
  color: var(--app-text-secondary, #94a3b8);
  margin-top: 6px;
}

.text-orange { color: #d97706; }
.text-green { color: #16a34a; }
.text-red { color: #dc2626; }

.metric-icon-wrap {
  width: 40px;
  height: 40px;
  border-radius: 10px;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 18px;
}

.color-orange { background: rgba(217, 119, 6, 0.12); color: #d97706; }
.color-green { background: rgba(22, 163, 74, 0.12); color: #16a34a; }
.color-red { background: rgba(220, 38, 38, 0.12); color: #dc2626; }

.status-dot {
  display: inline-block;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  margin-right: 4px;
}
.status-dot.online { background: #16a34a; }

.code-id {
  font-family: 'SF Mono', Consolas, monospace;
  font-size: 12px;
  background: var(--app-code-bg, #f1f5f9);
  padding: 2px 6px;
  border-radius: 4px;
}

.text-muted-sub {
  font-size: 12px;
  color: var(--app-text-secondary, #94a3b8);
}

.budget-amount {
  font-weight: 600;
}

.actions-group {
  display: flex;
  gap: 4px;
}

.mr-1 {
  margin-right: 4px;
}

.detail-drawer-body {
  padding: 0 8px;
}

.drawer-actions {
  margin-top: 20px;
  display: flex;
  gap: 12px;
}
</style>
