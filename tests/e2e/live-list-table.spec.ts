import { expect, test, type Page } from '@playwright/test';

// 故意让监控中和已停止交错，检查实际行序。主播名称升序与接口顺序一致。
const rooms = [
  { id: 'pinned', pinned: true, listening: false },
  { id: 'stopped1', listening: false },
  { id: 'notify', listening: true, notify_only: true },
  { id: 'stopped2', listening: false },
  { id: 'monitor', listening: true },
  { id: 'preparing', listening: true, recording_preparing: true },
  { id: 'recording', listening: true, recording: true, notify_only: true },
  { id: 'init', listening: true, initializing: true },
].map((room, index) => ({
  ...room, host_name: '主播' + index, room_name: '房间' + room.id, live_url: '#',
  platform_cn_name: ['pinned', 'stopped1', 'notify', 'recording'].includes(room.id) ? '抖音' : '哔哩哔哩',
}));

async function expectRooms(page: Page, ...ids: string[]) {
  const rows = page.locator('tr.ant-table-row');
  await expect.poll(() => rows.evaluateAll(items => items.map(row => row.getAttribute('data-row-key'))))
    .toEqual(ids);
}

const descending = ['pinned', 'recording', 'preparing', 'monitor', 'notify', 'init', 'stopped1', 'stopped2'];

async function filterBy(page: Page, column: string, ...values: string[]) {
  await page.getByRole('columnheader', { name: column }).locator('.ant-table-filter-trigger').click();
  const menu = page.locator('.ant-table-filter-dropdown:visible');
  if (!values.length) await menu.getByRole('button', { name: /Reset|重置/ }).click();
  for (const value of values) {
    await menu.getByText(value, { exact: true }).click();
  }
  await menu.getByRole('button', { name: /OK|确/ }).click();
  await expect(menu).toHaveCount(0);
}

test.beforeEach(async ({ page }) => {
  await page.route('**/api/lives', route => route.fulfill({ json: rooms }));
});

test('运行状态默认降序，取消和切换方向时仍保持置顶', async ({ page }) => {
  await page.goto('/');
  const status = page.getByRole('columnheader', { name: '运行状态' });
  await expect(status).toHaveAttribute('aria-sort', 'descending');
  await expectRooms(page, ...descending);

  await status.getByText('运行状态').click();
  await page.reload();
  await expectRooms(page, ...rooms.map(room => room.id));
  await status.getByText('运行状态').click();
  await expect(status).toHaveAttribute('aria-sort', 'ascending');
  await expectRooms(page, 'pinned', 'stopped1', 'stopped2', 'init', 'notify', 'monitor', 'preparing', 'recording');
  await status.getByText('运行状态').click();
  await expectRooms(page, ...descending);
});

test('平台和多选状态筛选在排序、刷新和逐列重置后保持一致', async ({ page }) => {
  await page.goto('/');
  await expect(page.locator('tr.ant-table-row')).toHaveCount(rooms.length);
  await filterBy(page, '直播平台', '抖音');
  await filterBy(page, '运行状态', '监控中', '录制中');
  await page.getByRole('columnheader', { name: '主播名称' }).click();
  await expectRooms(page, 'notify', 'recording');
  await page.reload();
  await expectRooms(page, 'notify', 'recording');

  await filterBy(page, '直播平台');
  await page.reload();
  await expectRooms(page, 'notify', 'monitor', 'recording', 'init');
  await filterBy(page, '运行状态');
  await page.reload();
  await expectRooms(page, ...rooms.map(room => room.id));
});

test('列表自动刷新不撤销筛选菜单中尚未确认的选择', async ({ page }) => {
  await page.clock.install();
  await page.addInitScript(() => {
    localStorage.setItem('bililive_go_local_settings', JSON.stringify({ enableListSSE: false, pollIntervalSeconds: 3 }));
  });
  await page.goto('/');
  await filterBy(page, '运行状态', '监控中');
  await expectRooms(page, 'monitor', 'notify', 'init');

  await page.getByRole('columnheader', { name: '运行状态' }).locator('.ant-table-filter-trigger').click();
  const menu = page.locator('.ant-table-filter-dropdown:visible');
  await menu.getByText('录制中', { exact: true }).click();
  // 另一端置顶了不同平台的房间，平台在接口中的出现顺序也随之改变。
  const monitor = rooms.find(room => room.id === 'monitor')!;
  await page.route('**/api/lives', route => route.fulfill({
    json: [{ ...monitor, pinned: true }, ...rooms.filter(room => room !== monitor)],
  }));
  const refreshed = page.waitForResponse('**/api/lives');
  await page.clock.fastForward(3000);
  await refreshed;
  await expect(page.locator('#row-live-monitor')).toHaveClass(/pinned-live-row/);
  await menu.getByRole('button', { name: /OK|确/ }).click();
  await expectRooms(page, 'monitor', 'recording', 'notify', 'init');
});

test('首批房间数据到达时保留用户新勾选的状态', async ({ page }) => {
  await page.goto('/');
  await filterBy(page, '运行状态', '监控中');
  await expectRooms(page, 'monitor', 'notify', 'init');

  let respond!: () => void;
  const pending = new Promise<void>(resolve => { respond = resolve; });
  await page.route('**/api/lives', async route => {
    await pending;
    await route.fulfill({ json: rooms });
  });
  await page.reload();
  await page.getByRole('columnheader', { name: '运行状态' }).locator('.ant-table-filter-trigger').click();
  const menu = page.locator('.ant-table-filter-dropdown:visible');
  await menu.getByText('录制中', { exact: true }).click();
  respond();
  await expectRooms(page, 'monitor', 'notify', 'init');
  await menu.getByRole('button', { name: /OK|确/ }).click();
  await expectRooms(page, 'recording', 'monitor', 'notify', 'init');
});

test('从配置页跳转时可查看被筛掉的房间，返回列表仍保留筛选', async ({ page }) => {
  await page.route('**/api/lives/monitor', route => route.fulfill({ json: { ...rooms.find(room => room.id === 'monitor'), live_id: 'monitor' } }));
  await page.route('**/api/lives/monitor/logs*', route => route.fulfill({ json: { lines: [] } }));
  await page.goto('/');
  await filterBy(page, '直播平台', '抖音');
  await filterBy(page, '运行状态', '录制中');
  await expectRooms(page, 'recording');

  await page.goto('/#/?room=monitor&other=1');
  await page.reload();
  await expect(page.locator('#row-live-monitor + .ant-table-expanded-row')).toBeVisible();
  await page.reload();
  await expectRooms(page, 'recording');
  await expect(page).toHaveURL(/#\/\?other=1$/);
});

test('已移除的平台和无效的存储值不会隐藏列表', async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('liveListFilteredInfo', JSON.stringify({ tags: ['过期状态'], address: ['旧平台'] }));
    localStorage.setItem('liveListSortedInfo', 'null');
  });
  await page.goto('/');
  await expectRooms(page, ...descending);
});

test('修改状态筛选保留暂时缺席的平台，重置平台筛选后不再恢复', async ({ page }) => {
  const extra = { ...rooms.find(room => room.id === 'monitor')!, id: 'extra', platform_cn_name: '快手' };
  let available = true;
  await page.route('**/api/lives', route => route.fulfill({ json: available ? [...rooms, extra] : rooms }));
  await page.goto('/');
  await filterBy(page, '直播平台', '抖音', '快手');
  available = false;
  await page.reload();
  await filterBy(page, '运行状态', '监控中');
  await expectRooms(page, 'notify');
  available = true;
  await page.reload();
  await expectRooms(page, 'extra', 'notify');

  available = false;
  await page.reload();
  await filterBy(page, '直播平台');
  available = true;
  await page.reload();
  await expectRooms(page, 'monitor', 'extra', 'notify', 'init');
});

test.describe('窄屏列表', () => {
  test.use({ viewport: { width: 390, height: 844 }, contextOptions: { screen: { width: 390, height: 844 } } });

  test('隐藏平台列时只应用状态筛选，并保留平台偏好', async ({ page }) => {
    await page.addInitScript(() => {
      localStorage.setItem('liveListFilteredInfo', JSON.stringify({ address: ['抖音'], tags: ['监控中'] }));
    });
    await page.goto('/');
    await expectRooms(page, 'monitor', 'notify', 'init');
    await expect(page.getByRole('columnheader', { name: '直播平台' })).toHaveCount(0);
    await filterBy(page, '运行状态', '录制中');
    await expectRooms(page, 'recording', 'monitor', 'notify', 'init');
    const saved = await page.evaluate(() => JSON.parse(localStorage.getItem('liveListFilteredInfo')!));
    expect(saved.address).toEqual(['抖音']);
  });
});
