import { test, expect } from '@playwright/test'
import { stubLoggedIn } from './_stubs'

test('team access keeps tab labels and counts together at desktop and phone widths', async ({ page }) => {
  await stubLoggedIn(page)
  const access = { userId: 'admin', teamId: 'team', modeEpoch: 1, revision: 1, catalogVersion: 1 }
  const responses: Record<string, unknown> = {
    '/api/auth/session': { username: 'admin', userId: 'admin', multiTenant: true, instanceAdmin: true },
    '/api/access/teams': [{ id: 'team', name: 'Product engineering · Platform services', revision: 1 }],
    '/api/access/catalog': { version: 1, actions: [] },
    '/api/access/teams/team/navigation': { ...access, pages: ['page.members', 'page.roles'] },
    '/api/access/teams/team/capabilities': { 'member.read': true, 'role.read': true, 'choices.read': true },
    '/api/access/teams/team/choices': { projects: [], environments: [] },
    '/api/access/users': { users: [], nextCursor: '' },
  }
  await page.route(url => url.pathname.startsWith('/api/'), route => {
    const path = new URL(route.request().url()).pathname
    if (path === '/api/access/teams/team/decisions') {
      const { queries } = route.request().postDataJSON()
      return route.fulfill({ json: { ...access, allowed: queries.map(() => false) } })
    }
    if (path in responses) return route.fulfill({ json: responses[path] })
    return route.fallback()
  })
  await page.goto('/settings/access')
  const tabs = page.locator('.access-tabs button')
  await expect(tabs).toHaveCount(3)
  for (const width of [1360, 768, 375]) {
    await page.setViewportSize({ width, height: 850 })
    const toolbar = page.locator('.access-toolbar')
    await expect.poll(() => toolbar.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    for (const tab of await tabs.all()) {
      await tab.click()
      await expect(tab).toHaveAttribute('aria-pressed', 'true')
      await page.evaluate(() => document.fonts.ready.then(() => true))
      const singleLine = await tab.evaluate(el => {
        const range = document.createRange()
        range.selectNodeContents(el)
        const lines = Array.from(range.getClientRects()).filter(r => r.width > 0)
        return lines.length > 0 && lines.every(r => r.top < lines[0]!.bottom && r.bottom > lines[0]!.top)
      })
      expect(singleLine, `tab at ${width}px`).toBe(true)
    }
  }
})
