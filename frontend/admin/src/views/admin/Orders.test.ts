import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createApp, type App } from 'vue'
import Orders from './Orders.vue'
import { adminAPI } from '@/api/admin'
import { confirmAction } from '@/utils/confirm'
import { notifyError, notifySuccess } from '@/utils/notify'

const auth = vi.hoisted(() => ({ isSuper: true }))
vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key, locale: { value: 'zh-CN' } }),
}))
vi.mock('vue-router', () => ({ useRoute: () => ({ query: {} }) }))
vi.mock('@/stores/auth', () => ({ useAdminAuthStore: () => auth }))
vi.mock('@/api/admin', () => ({
  adminAPI: { getOrders: vi.fn(), getSettings: vi.fn(), deleteOrder: vi.fn(), batchDeleteOrders: vi.fn() },
}))
vi.mock('@/utils/confirm', () => ({ confirmAction: vi.fn() }))
vi.mock('@/utils/notify', () => ({ notifyError: vi.fn(), notifySuccess: vi.fn() }))
vi.mock('@/utils/clipboard', () => ({ copyText: vi.fn() }))
vi.mock('./components/OrderDetailDialog.vue', () => ({ default: { render: () => null } }))
vi.mock('./components/OrderFulfillmentModal.vue', () => ({ default: { render: () => null } }))

let app: App | undefined
let root: HTMLDivElement

const buttons = (key: string) => [...root.querySelectorAll('button')].filter((node) => node.textContent?.trim() === key)

async function mount() {
  root = document.createElement('div')
  document.body.appendChild(root)
  app = createApp(Orders)
  app.mount(root)
  await vi.waitFor(() => expect(root.textContent).toContain('NO-2'))
}

beforeEach(() => {
  vi.clearAllMocks()
  auth.isSuper = true
  const orders = [1, 2].map((id) => ({ id, order_no: `NO-${id}`, status: 'canceled', total_amount: '1', currency: 'CNY' }))
  vi.mocked(adminAPI.getOrders).mockResolvedValue({
    data: { data: orders, pagination: { page: 2, page_size: 20, total: 22, total_page: 2 } },
  } as never)
  vi.mocked(adminAPI.getSettings).mockResolvedValue({ data: { data: {} } } as never)
  vi.mocked(confirmAction).mockResolvedValue(true as never)
})

afterEach(() => {
  app?.unmount()
  app = undefined
  root?.remove()
})

describe('order deletion', () => {
  it('hides delete controls from non-super admins', async () => {
    auth.isSuper = false
    await mount()
    expect(buttons('admin.common.delete')).toHaveLength(0)
    expect(root.querySelectorAll('[role="checkbox"]')).toHaveLength(0)
  })

  it('does nothing when the confirmation is dismissed', async () => {
    vi.mocked(confirmAction).mockResolvedValue(false as never)
    await mount()
    buttons('admin.common.delete')[0]!.click()
    await vi.waitFor(() => expect(confirmAction).toHaveBeenCalled())
    expect(adminAPI.deleteOrder).not.toHaveBeenCalled()
  })

  it('deletes a single order and reloads the current page', async () => {
    vi.mocked(adminAPI.deleteOrder).mockResolvedValue({ data: {} } as never)
    await mount()
    buttons('admin.common.delete')[1]!.click()
    await vi.waitFor(() => expect(adminAPI.deleteOrder).toHaveBeenCalledWith(2))
    await vi.waitFor(() => expect(adminAPI.getOrders).toHaveBeenLastCalledWith(expect.objectContaining({ page: 2 })))
  })

  it('batch deletes the selection and reports partial failures', async () => {
    vi.mocked(adminAPI.batchDeleteOrders).mockResolvedValue({
      data: { data: { total: 2, success_count: 1, failures: [{ id: 2, message: 'busy' }] } },
    } as never)
    await mount()
    root.querySelector<HTMLElement>('[role="checkbox"]')!.click()
    await vi.waitFor(() => expect(buttons('admin.orders.delete.batch')).toHaveLength(1))
    buttons('admin.orders.delete.batch')[0]!.click()
    await vi.waitFor(() => expect(adminAPI.batchDeleteOrders).toHaveBeenCalledWith([1, 2]))
    await vi.waitFor(() => expect(notifyError).toHaveBeenCalled())
    expect(notifySuccess).toHaveBeenCalled()
  })

  it('falls back one page after the current page is emptied', async () => {
    vi.mocked(adminAPI.batchDeleteOrders).mockResolvedValue({
      data: { data: { total: 2, success_count: 2, failures: [] } },
    } as never)
    await mount()
    root.querySelector<HTMLElement>('[role="checkbox"]')!.click()
    await vi.waitFor(() => expect(buttons('admin.orders.delete.batch')).toHaveLength(1))
    buttons('admin.orders.delete.batch')[0]!.click()
    await vi.waitFor(() => expect(adminAPI.getOrders).toHaveBeenLastCalledWith(expect.objectContaining({ page: 1 })))
    expect(notifyError).not.toHaveBeenCalled()
  })
})
