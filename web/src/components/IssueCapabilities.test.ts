import { flushPromises, mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import { http } from '../api/http'
import messages from '../i18n/locales/en/issueCapabilities'
import IntegrationZonePanel from './IntegrationZonePanel.vue'
import RunCleanupDialog from './RunCleanupDialog.vue'

vi.mock('../api/http', () => ({
  http: { get: vi.fn(), post: vi.fn(), put: vi.fn() },
  HttpError: Error,
}))

const i18n = createI18n({
  legacy: false,
  locale: 'en',
  messages: { en: { issueCapabilities: messages, common: { refresh: 'Refresh', save: 'Save' }, access: { close: 'Close' } } },
})

describe('issue capability controls', () => {
  it('submits ordered branches, and displays conflicts with the published commit', async () => {
    const zone = {
      enabled: true, revision: 2, base: 'main', target: 'test_common',
      branches: ['feature-a'], autoRebuild: false, publishedCommit: 'a'.repeat(40),
    }
    vi.mocked(http.get).mockResolvedValue(zone)
    vi.mocked(http.put).mockResolvedValue({ ...zone, revision: 3, branches: ['feature-b'], conflicts: ['file.txt'] })
    const panel = mount(IntegrationZonePanel, { props: { projectId: 'project-a' }, global: { plugins: [i18n] } })
    await flushPromises()
    await panel.get('button[aria-label="Remove feature-a"]').trigger('click')
    await panel.findAll('input')[3].setValue('feature-b')
    await panel.findAll('input')[3].trigger('keydown', { key: 'Enter' })
    await panel.get('form').trigger('submit')
    await flushPromises()
    expect(http.put).toHaveBeenCalledWith('/api/projects/project-a/integration-zone', {
      enabled: true, revision: 2, base: 'main', target: 'test_common', branches: ['feature-b'], autoRebuild: false,
    })
    expect(panel.text()).toContain('file.txt')
    expect(panel.text()).toContain('aaaaaaaa')
    panel.unmount()
  })

  it('cleans only reviewed eligible runs and reports retained resources', async () => {
    vi.mocked(http.get).mockResolvedValue({
      runs: [{ id: 'eligible-run', recordEligible: true }, { id: 'held-run', recordEligible: false, recordBlockedBy: 'run_resource_hold' }],
      truncated: false,
    })
    vi.mocked(http.post).mockResolvedValue({
      runs: [{ id: 'eligible-run', deleted: true, resources: [{ kind: 'jar', name: 'shared.jar', state: 'retained', reason: 'shared' }] }],
      partial: false,
    })
    const panel = mount(RunCleanupDialog, { global: { plugins: [i18n] } })
    await panel.get('input').setValue('eligible-run')
    await panel.get('form').trigger('submit')
    await flushPromises()
    await panel.get('footer button').trigger('click')
    await flushPromises()
    expect(http.post).toHaveBeenCalledWith('/api/retention/cleanup', { runIds: ['eligible-run'], confirmed: true })
    expect(panel.text()).toContain('Referenced by another run')
    expect(panel.emitted('cleaned')).toHaveLength(1)
    panel.unmount()
  })
})
