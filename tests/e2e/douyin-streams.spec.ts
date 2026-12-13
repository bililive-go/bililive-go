import { expect, test } from '@playwright/test';

// 拦截房间接口，避免依赖某个公开直播间恰好开播或提供真原画。
const room = {
  id: 'douyin-test', live_url: 'https://live.douyin.com/123', platform_cn_name: '抖音',
  host_name: '测试主播', room_name: '抖音选流', listening: true, status: true,
  notify_only: true, recording: false, initializing: false,
};

const detail = {
  ...room, live_id: room.id, platform_key: 'douyin', platform: '抖音',
  raw_url: room.live_url, room_config: { url: room.live_url },
};

const streams = [
  { quality: 'origin', description: '原画', format: 'flv', width: 720, height: 1270 },
  { quality: 'real_origin', description: '真原画', format: 'flv', width: 1088, height: 1920 },
  { quality: 'real_origin', description: '真原画', format: 'flv', index: '1' },
  { quality: 'origin', description: '原画', format: 'hls' },
].map(s => ({
  ...s, attributes_for_stream_select: { '画质': s.quality, format_name: s.format, index: s.index ?? '0' },
}));

test.beforeEach(async ({ page }) => {
  await page.route('**/api/lives', route => route.fulfill({ json: [room] }));
});

test('仅提醒房间按需获取候选，按画质筛选并保存真原画', async ({ page }) => {
  let refreshed = false;
  await page.route('**/api/lives/douyin-test*', route => {
    if (new URL(route.request().url()).searchParams.get('refresh_streams') === '1') refreshed = true;
    return route.fulfill({ json: refreshed ? {
      ...detail, available_streams: streams,
      available_stream_attributes: streams.map(s => s.attributes_for_stream_select),
    } : detail });
  });
  await page.route('**/api/lives/douyin-test/switchStream', route => route.fulfill({ json: { success: true } }));
  await page.goto('/');
  await page.locator('.ant-table-row-expand-icon').first().click();
  const panel = page.locator('.ant-table-expanded-row');
  await panel.getByRole('button', { name: '获取可用流' }).click();
  await expect(panel.getByText('标称 720×1270')).toBeVisible();
  await panel.getByRole('combobox', { name: '画质' }).click();
  await page.locator('.ant-select-item-option').filter({ hasText: '真原画（real_origin）' }).click();
  await expect(panel.getByText('筛选结果：2 / 4 个流')).toBeVisible();
  await panel.getByRole('combobox', { name: '线路' }).click();
  await page.locator('.ant-select-item-option-content').filter({ hasText: /^0$/ }).click();
  await expect(panel.getByText('筛选结果：1 / 4 个流')).toBeVisible();
  await expect(panel.getByText('标称 1088×1920')).toBeVisible();
  await expect(panel.getByText('线路: 0')).toBeVisible();
  const request = page.waitForRequest(req => req.url().endsWith('/douyin-test/switchStream'));
  await panel.locator('.ant-list-item').filter({ hasText: '真原画（real_origin）' }).getByRole('button').click();
  expect((await request).postDataJSON()).toEqual({
    quality: 'real_origin', attributes: { '画质': 'real_origin', format_name: 'flv', index: '0' },
  });
});

test('固定旧版工具时保留默认流并提示升级', async ({ page }) => {
  await page.route('**/api/lives/douyin-test', route => route.fulfill({
    json: { ...detail, available_streams: [{ quality: '', format: 'flv' }] },
  }));
  await page.goto('/');
  await page.locator('.ant-table-row-expand-icon').first().click();
  const panel = page.locator('.ant-table-expanded-row');
  await expect(panel.getByText(/当前工具只返回默认流/)).toBeVisible();
  await expect(panel.locator('.ant-list-item').filter({ hasText: '默认流' }).getByRole('button')).toHaveCount(0);
});
