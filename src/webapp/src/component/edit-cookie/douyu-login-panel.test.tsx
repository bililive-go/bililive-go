import React from 'react';
import { createRoot, Root } from 'react-dom/client';
import { act } from 'react-dom/test-utils';
import QRCode from 'qrcode';
import API from '../../utils/api';
import DouyuLoginPanel from './douyu-login-panel';

jest.mock('qrcode', () => ({ toDataURL: jest.fn() }));
jest.mock('antd', () => ({
    Button: 'button',
    Spin: () => null,
    Input: { TextArea: () => null },
    Badge: () => null,
    Divider: () => null,
    Alert: () => null,
    notification: { success: jest.fn() },
}));

const session = (code: string, expire = 300) => ({
    err_no: 0, data: { code, expire, qr_url: `https://example.org/login?code=${code}&next=a%2Fb` },
});
const pollResult = (state: string) => ({ err_no: 0, data: { state } });
const imageURL = 'data:image/png;base64,AAAA';
const encode = QRCode.toDataURL as jest.Mock;
const getCode = jest.fn();
const poll = jest.fn();
const onSuccess = jest.fn();
const api = Object.assign(new API(), {
    getDouyuAuthStatus: async () => ({ err_no: 0, data: {} }),
    getDouyuQRCode: getCode,
    pollDouyuQRCode: poll,
});

let container: HTMLDivElement;
let root: Root;
const frame = () => container.querySelector('.qr-frame')!;
const image = () => frame().querySelector('img')!;
const render = (cookie = '') => act(async () => {
    root.render(<DouyuLoginPanel initialCookie={cookie} api={api} onScanSuccess={onSuccess} />);
});
const advance = (ms: number) => act(async () => { jest.advanceTimersByTime(ms); });
const loadImage = () => act(() => { image().dispatchEvent(new Event('load')); });
const retry = () => act(async () => { frame().querySelector('button')!.click(); });

beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    jest.useFakeTimers();
    container = document.createElement('div');
    root = createRoot(container);
    getCode.mockResolvedValue(session('first'));
    poll.mockResolvedValue(pollResult('waiting'));
    encode.mockResolvedValue(imageURL);
});

afterEach(() => {
    act(() => root.unmount());
    jest.useRealTimers();
    jest.clearAllMocks();
});

test('直接编码原始链接，图片可见后才提示扫码并使用对应的会话轮询', async () => {
    poll.mockResolvedValueOnce(pollResult('scanned')).mockResolvedValueOnce(pollResult('success'));
    await render();
    expect(encode).toHaveBeenCalledWith(session('first').data.qr_url, { margin: 4 });
    expect(image().src).toBe(imageURL);
    await advance(4000);
    expect(container.textContent).not.toContain('请用斗鱼 App 扫码');
    expect(poll).not.toHaveBeenCalled();

    loadImage();
    expect(container.textContent).toContain('请用斗鱼 App 扫码');
    await advance(2000);
    expect(poll).toHaveBeenCalledWith('first');
    expect(container.textContent).toContain('请在手机上确认登录');
    await advance(2000);
    await advance(300000);
    expect(onSuccess).toHaveBeenCalledTimes(1);
    expect(poll).toHaveBeenCalledTimes(2);
    expect(frame().textContent).toContain('登录成功');
});

test.each(['生成失败', '图片错误', '图片超时'])('%s时框内提示并允许刷新，旧图不能启动轮询', async reason => {
    getCode.mockResolvedValueOnce(session('old'));
    if (reason === '生成失败') encode.mockRejectedValueOnce(new Error());
    await render();
    const previous = image();
    if (reason === '图片错误') act(() => { previous.dispatchEvent(new Event('error')); });
    if (reason === '图片超时') await advance(10000);
    expect(frame().querySelector('[role="alert"]')?.textContent).toContain('二维码加载失败，请重试');
    expect(frame().querySelector('button')?.textContent).toBe('刷新二维码');
    expect(image()).toBeNull();
    expect(container.textContent).not.toContain('请用斗鱼 App 扫码');

    await retry();
    previous?.dispatchEvent(new Event('load'));
    await advance(2000);
    expect(poll).not.toHaveBeenCalled();
    loadImage();
    await advance(2000);
    expect(getCode).toHaveBeenCalledTimes(2);
    expect(poll.mock.calls).toEqual([['first']]);
});

test('生成超时后刷新，迟到的旧图不能覆盖新码', async () => {
    let finish!: (url: string) => void;
    encode.mockReturnValueOnce(new Promise<string>(resolve => { finish = resolve; }));
    await render();
    await advance(10000);
    expect(frame().textContent).toContain('二维码加载失败，请重试');
    await retry();
    await act(async () => { finish('data:image/png;base64,BBBB'); });
    expect(image().src).toBe(imageURL);
});

test('取码失败时保留后端错误详情和原有 Cookie 的诊断信息', async () => {
    getCode.mockRejectedValueOnce(new Error('斗鱼登录接口返回 HTTP 504'));
    await render('acf_nickname=test');
    expect(frame().textContent).toContain('获取二维码失败');
    expect(container.textContent).toContain('斗鱼登录接口返回 HTTP 504');
    expect(container.textContent).toContain('当前 Cookie 未包含登录字段（acf_uid）');
    expect(container.textContent).not.toContain('请在左侧扫码登录');
});

test('取码断连、连续查询失败与过期分别提示，可在原弹窗重试', async () => {
    getCode.mockRejectedValueOnce(new TypeError('Failed to fetch'));
    poll.mockRejectedValue(new Error());
    await render();
    expect(frame().textContent).toContain('获取二维码失败');
    expect(container.textContent).toContain('请检查网络后重试');
    expect(encode).not.toHaveBeenCalled();
    await retry();
    loadImage();
    for (let i = 0; i < 6; i++) await advance(2000);
    expect(poll).toHaveBeenCalledTimes(5);
    expect(frame().textContent).toContain('登录状态查询失败');

    getCode.mockResolvedValueOnce(session('short', 3));
    await retry();
    await advance(3000);
    expect(frame().textContent).toContain('二维码已过期');
    expect(poll).toHaveBeenCalledTimes(5);
});

test.each([
    ['success', '登录成功'],
    ['save_failed', '登录 Cookie 保存失败'],
    ['waiting', '二维码已过期'],
    ['scanned', '二维码已过期'],
])('有效期内发出的最后一次查询在到期后返回 %s', async (state, expected) => {
    let finish!: (value: unknown) => void;
    getCode.mockResolvedValueOnce(session('short', 5));
    poll.mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
    await render();
    loadImage();
    await advance(6000);
    expect(container.textContent).toContain('正在确认登录结果');
    expect(image()).toBeNull();
    await act(async () => { finish(pollResult(state)); });
    await advance(30000);
    expect(frame().textContent).toContain(expected);
    expect(poll).toHaveBeenCalledTimes(1);
    expect(onSuccess).toHaveBeenCalledTimes(state === 'success' ? 1 : 0);
});

test('取码请求超时后重试，迟到的旧响应不能替换新码', async () => {
    let finish!: (value: unknown) => void;
    getCode.mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
    await render();
    await advance(20000);
    expect(frame().textContent).toContain('获取二维码失败');
    await retry();
    await act(async () => { finish(session('old')); });
    expect(encode).toHaveBeenCalledTimes(1);
    loadImage();
    await advance(2000);
    expect(poll.mock.calls).toEqual([['first']]);
});

test.each(['expired', 'success'])('最后一次查询超时后刷新，旧响应 %s 不能干扰新轮询', async state => {
    let finish!: (value: unknown) => void;
    getCode.mockResolvedValueOnce(session('old', 5));
    poll.mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
    await render();
    loadImage();
    await advance(25000);
    expect(frame().textContent).toContain('登录状态查询超时');
    await retry();
    loadImage();
    await act(async () => { finish(pollResult(state)); });
    await advance(2000);
    expect(onSuccess).toHaveBeenCalledTimes(state === 'success' ? 1 : 0);
    expect(poll.mock.calls).toEqual([['old'], ['first']]);
    expect(container.textContent).toContain('请用斗鱼 App 扫码');
});

test('关闭弹窗后忽略在途查询，不再轮询或通知父组件', async () => {
    let finish!: (value: unknown) => void;
    poll.mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
    await render();
    loadImage();
    await advance(2000);
    act(() => root.render(null));
    await act(async () => { finish(pollResult('success')); });
    await advance(300000);
    expect(poll).toHaveBeenCalledTimes(1);
    expect(onSuccess).not.toHaveBeenCalled();
});
