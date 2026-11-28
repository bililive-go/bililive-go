import React from 'react';
import { act } from 'react-dom/test-utils';
import { createRoot, Root } from 'react-dom/client';
import RootLayout, {
    MOBILE_MEDIA_QUERY,
    getInitialCollapsed,
    getIsMobileViewport,
    getSelectedMenuKey,
} from './index';

jest.mock('antd', () => {
    const ReactLib = require('react');

    const Layout: any = ({ children, className }: any) =>
        ReactLib.createElement('div', { className }, children);
    Layout.Header = ({ children, className }: any) =>
        ReactLib.createElement('header', { className }, children);
    Layout.Content = ({ children, className }: any) =>
        ReactLib.createElement('main', { className }, children);
    Layout.Sider = ({ children, className, collapsed }: any) =>
        ReactLib.createElement(
            'aside',
            { className, 'data-collapsed': String(Boolean(collapsed)) },
            children
        );

    const Button = ({ children, icon, onClick, className, ...rest }: any) =>
        ReactLib.createElement(
            'button',
            { type: 'button', className, onClick, ...rest },
            icon,
            children
        );

    const Drawer = ({ children, open, onClose, className, size, title }: any) =>
        open
            ? ReactLib.createElement(
                  'div',
                  {
                      className,
                      role: 'dialog',
                      'aria-label': title,
                      'data-size': String(size),
                  },
                  ReactLib.createElement('button', {
                      type: 'button',
                      className: 'mock-drawer-close',
                      onClick: onClose,
                  }),
                  children
              )
            : null;

    const Menu = ({ items = [], selectedKeys = [], onClick }: any) =>
        ReactLib.createElement(
            'ul',
            { 'data-selected-keys': selectedKeys.join(',') },
            items.map((item: any) =>
                ReactLib.createElement(
                    'li',
                    {
                        key: item.key,
                        'data-menu-key': item.key,
                        onClick: () => onClick && onClick({ key: item.key }),
                    },
                    item.label
                )
            )
        );

    return { Layout, Menu, Button, Drawer };
});

type MediaChangeListener = (event: MediaQueryListEvent) => void;

interface MockMediaQueryController {
    setMatches: (next: boolean) => void;
    getListenerCount: () => number;
}

function setupMatchMedia(
    initialMatches: boolean,
    options?: { legacyOnly?: boolean }
): MockMediaQueryController {
    let matches = initialMatches;
    const listeners = new Set<MediaChangeListener>();
    const legacyOnly = Boolean(options?.legacyOnly);

    const mockMatchMedia = jest.fn().mockImplementation((query: string) => {
        const base: Record<string, unknown> = {
            get matches() {
                return query === MOBILE_MEDIA_QUERY ? matches : false;
            },
            media: query,
            onchange: null,
            addListener: (listener: MediaChangeListener) => {
                if (query === MOBILE_MEDIA_QUERY) {
                    listeners.add(listener);
                }
            },
            removeListener: (listener: MediaChangeListener) => {
                if (query === MOBILE_MEDIA_QUERY) {
                    listeners.delete(listener);
                }
            },
            dispatchEvent: () => true,
        };

        if (!legacyOnly) {
            base.addEventListener = (_type: string, listener: MediaChangeListener) => {
                if (query === MOBILE_MEDIA_QUERY) {
                    listeners.add(listener);
                }
            };
            base.removeEventListener = (_type: string, listener: MediaChangeListener) => {
                if (query === MOBILE_MEDIA_QUERY) {
                    listeners.delete(listener);
                }
            };
        }

        return base;
    });

    Object.defineProperty(window, 'matchMedia', {
        writable: true,
        configurable: true,
        value: mockMatchMedia,
    });

    return {
        setMatches(next: boolean) {
            matches = next;
            const event = { matches: next, media: MOBILE_MEDIA_QUERY } as MediaQueryListEvent;
            listeners.forEach(listener => listener(event));
        },
        getListenerCount() {
            return listeners.size;
        },
    };
}

describe('RootLayout 辅助函数', () => {
    beforeEach(() => {
        localStorage.clear();
    });

    test.each([
        ['/', '1'],
        ['/unknown', '1'],
        ['/liveInfo', '2'],
        ['/liveInfo/detail', '2'],
        ['/configInfo', '3'],
        ['/danmaku', 'danmaku'],
        ['/fileList/sub', '4'],
        ['/tasks', 'tasks'],
        ['/iostats', 'iostats'],
        ['/update', 'update'],
    ])('路由 %s 对应选中菜单项 %s', (pathname, expectedKey) => {
        expect(getSelectedMenuKey(pathname)).toBe(expectedKey);
    });

    test('getInitialCollapsed 从 localStorage 恢复折叠状态', () => {
        expect(getInitialCollapsed()).toBe(false);
        localStorage.setItem('siderCollapsed', 'true');
        expect(getInitialCollapsed()).toBe(true);
        localStorage.setItem('siderCollapsed', 'false');
        expect(getInitialCollapsed()).toBe(false);
    });

    test('getIsMobileViewport 根据 matchMedia 结果返回视口类型', () => {
        setupMatchMedia(true);
        expect(getIsMobileViewport()).toBe(true);
        setupMatchMedia(false);
        expect(getIsMobileViewport()).toBe(false);
    });
});

describe('RootLayout 响应式导航渲染', () => {
    let container: HTMLDivElement;
    let root: Root;

    beforeEach(() => {
        (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
        localStorage.clear();
        window.location.hash = '#/';
        container = document.createElement('div');
        document.body.appendChild(container);
        root = createRoot(container);
    });

    afterEach(() => {
        act(() => {
            root.unmount();
        });
        container.remove();
        document.body.innerHTML = '';
    });

    test('桌面视口渲染侧边栏且不渲染移动端汉堡按钮，支持折叠状态持久化', () => {
        setupMatchMedia(false);

        act(() => {
            root.render(
                <RootLayout>
                    <div>页面内容</div>
                </RootLayout>
            );
        });

        expect(container.querySelector('.side-bar')).not.toBeNull();
        expect(container.querySelector('.mobile-menu-button')).toBeNull();

        const collapseBtn = container.querySelector('.side-bar button') as HTMLButtonElement | null;
        expect(collapseBtn).not.toBeNull();
        expect(collapseBtn?.textContent).toContain('收起菜单');
        expect(collapseBtn?.getAttribute('aria-expanded')).toBe('true');

        act(() => {
            collapseBtn?.click();
        });

        expect(localStorage.getItem('siderCollapsed')).toBe('true');
        const expandBtn = container.querySelector('.side-bar button');
        expect(expandBtn).not.toBeNull();
        expect(expandBtn?.textContent).not.toContain('收起菜单');
        expect(expandBtn?.getAttribute('aria-expanded')).toBe('false');
    });

    test('移动视口显示汉堡按钮并可打开/关闭抽屉，切回桌面视口后自动恢复侧边栏', () => {
        const media = setupMatchMedia(true);

        act(() => {
            root.render(
                <RootLayout>
                    <div>页面内容</div>
                </RootLayout>
            );
        });

        expect(container.querySelector('.side-bar')).toBeNull();
        const menuBtn = container.querySelector('button[aria-label="打开导航菜单"]') as HTMLButtonElement | null;
        expect(menuBtn).not.toBeNull();
        expect(menuBtn?.getAttribute('aria-expanded')).toBe('false');

        // 点击汉堡按钮打开抽屉
        act(() => {
            menuBtn?.click();
        });
        expect(menuBtn?.getAttribute('aria-expanded')).toBe('true');
        const drawer = container.querySelector('.mobile-nav-drawer');
        expect(drawer).not.toBeNull();
        expect(drawer?.getAttribute('data-size')).toBe('240');

        // 点击菜单项后自动关闭抽屉并同步高亮路由
        const liveInfoItem = container.querySelector('[data-menu-key="2"] a') as HTMLAnchorElement | null;
        act(() => {
            liveInfoItem?.click();
        });
        expect(container.querySelector('.mobile-nav-drawer')).toBeNull();
        expect(menuBtn?.getAttribute('aria-expanded')).toBe('false');

        // 再次打开抽屉后切回桌面视口，抽屉自动关闭且恢复侧边栏
        act(() => {
            menuBtn?.click();
        });
        expect(container.querySelector('.mobile-nav-drawer')).not.toBeNull();

        act(() => {
            media.setMatches(false);
        });
        expect(container.querySelector('.side-bar')).not.toBeNull();
        expect(container.querySelector('.mobile-menu-button')).toBeNull();
        expect(container.querySelector('.mobile-nav-drawer')).toBeNull();
        expect(container.querySelector('ul')?.getAttribute('data-selected-keys')).toBe('2');

        // 卸载后应清理 mediaQuery 监听器
        act(() => {
            root.unmount();
        });
        expect(media.getListenerCount()).toBe(0);
    });

    test('兼容旧版浏览器的 MediaQueryList addListener/removeListener', () => {
        const media = setupMatchMedia(false, { legacyOnly: true });

        act(() => {
            root.render(
                <RootLayout>
                    <div>页面内容</div>
                </RootLayout>
            );
        });

        expect(media.getListenerCount()).toBe(1);
        expect(container.querySelector('.side-bar')).not.toBeNull();

        act(() => {
            media.setMatches(true);
        });
        expect(container.querySelector('.side-bar')).toBeNull();
        expect(container.querySelector('.mobile-menu-button')).not.toBeNull();

        act(() => {
            root.unmount();
        });
        expect(media.getListenerCount()).toBe(0);
    });
});
