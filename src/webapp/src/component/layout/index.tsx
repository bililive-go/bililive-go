import React, { useEffect, useMemo, useState } from 'react';
import { HashRouter as Router, Link, useLocation } from 'react-router-dom';
import { Layout, Menu, Button, Drawer } from 'antd';
import type { MenuProps } from 'antd';
import {
    MonitorOutlined,
    UnorderedListOutlined,
    DashboardOutlined,
    SettingOutlined,
    FolderOutlined,
    ToolOutlined,
    MenuOutlined,
    MenuFoldOutlined,
    MenuUnfoldOutlined,
    LineChartOutlined,
    CloudUploadOutlined,
    CalendarOutlined,
    CommentOutlined
} from '@ant-design/icons';
import './layout.css';

const { Header, Content, Sider } = Layout;
// 功能开关：IO 统计（开发中，设为 false 隐藏 UI）
const ENABLE_IO_STATS_UI = false;
// localStorage key 用于保存桌面端侧边栏收起状态
const SIDER_COLLAPSED_KEY = 'siderCollapsed';
// 移动端视口断点
export const MOBILE_MEDIA_QUERY = '(max-width: 768px)';

interface Props {
    children?: React.ReactNode;
}

export function getInitialCollapsed(): boolean {
    try {
        const saved = localStorage.getItem(SIDER_COLLAPSED_KEY);
        if (saved !== null) {
            return saved === 'true';
        }
    } catch (e) {
        console.error('读取侧边栏状态失败:', e);
    }
    return false;
}

export function getIsMobileViewport(): boolean {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
        return false;
    }
    return window.matchMedia(MOBILE_MEDIA_QUERY).matches;
}

export function getSelectedMenuKey(pathname: string): string {
    if (pathname.startsWith('/liveInfo')) {
        return '2';
    }
    if (pathname.startsWith('/configInfo')) {
        return '3';
    }
    if (pathname.startsWith('/danmaku')) {
        return 'danmaku';
    }
    if (pathname.startsWith('/fileList')) {
        return '4';
    }
    if (pathname.startsWith('/tasks')) {
        return 'tasks';
    }
    if (pathname.startsWith('/iostats')) {
        return 'iostats';
    }
    if (pathname.startsWith('/update')) {
        return 'update';
    }
    return '1';
}

const LayoutShell: React.FC<Props> = ({ children }) => {
    const location = useLocation();
    const [collapsed, setCollapsed] = useState<boolean>(getInitialCollapsed);
    const [isMobile, setIsMobile] = useState<boolean>(getIsMobileViewport);
    const [drawerOpen, setDrawerOpen] = useState<boolean>(false);

    useEffect(() => {
        if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
            return;
        }
        const mediaQuery = window.matchMedia(MOBILE_MEDIA_QUERY);
        const handleMediaChange = (event: MediaQueryListEvent) => {
            setIsMobile(event.matches);
            if (!event.matches) {
                setDrawerOpen(false);
            }
        };

        // 同步初始视口状态
        setIsMobile(mediaQuery.matches);

        if (typeof mediaQuery.addEventListener === 'function') {
            mediaQuery.addEventListener('change', handleMediaChange);
            return () => {
                mediaQuery.removeEventListener('change', handleMediaChange);
            };
        }

        // 兼容旧版浏览器的 MediaQueryList 监听 API
        mediaQuery.addListener(handleMediaChange);
        return () => {
            mediaQuery.removeListener(handleMediaChange);
        };
    }, []);

    // 路由切换时自动关闭移动端导航抽屉
    useEffect(() => {
        setDrawerOpen(false);
    }, [location.pathname]);

    const toggleCollapsed = () => {
        const nextCollapsed = !collapsed;
        setCollapsed(nextCollapsed);
        // 保存到 localStorage
        try {
            localStorage.setItem(SIDER_COLLAPSED_KEY, String(nextCollapsed));
        } catch (e) {
            console.error('保存侧边栏状态失败:', e);
        }
    };

    const selectedKeys = useMemo(
        () => [getSelectedMenuKey(location.pathname)],
        [location.pathname]
    );

    const menuItems: MenuProps['items'] = useMemo(() => [
        {
            key: '1',
            icon: <MonitorOutlined />,
            label: <Link to="/">监控列表</Link>,
        },
        {
            key: '2',
            icon: <DashboardOutlined />,
            label: <Link to="/liveInfo">系统状态</Link>,
        },
        {
            key: '3',
            icon: <SettingOutlined />,
            label: <Link to="/configInfo">设置</Link>,
        },
        {
            key: 'danmaku',
            icon: <CommentOutlined />,
            label: <Link to="/danmaku">弹幕</Link>,
        },
        {
            key: '4',
            icon: <FolderOutlined />,
            label: <Link to="/fileList">文件</Link>,
        },
        {
            key: '5',
            icon: <ToolOutlined />,
            label: <a href="/tools/" target="_blank" rel="noopener noreferrer">工具</a>,
        },
        {
            key: 'tasks',
            icon: <UnorderedListOutlined />,
            label: <Link to="/tasks">任务队列</Link>,
        },
        {
            key: 'scheduler',
            icon: <CalendarOutlined />,
            label: <a href="/scheduler/" target="_blank" rel="noopener noreferrer">调度器</a>,
        },
        ...(ENABLE_IO_STATS_UI ? [{
            key: 'iostats',
            icon: <LineChartOutlined />,
            label: <Link to="/iostats">IO 统计</Link>,
        }] : []),
        {
            key: 'update',
            icon: <CloudUploadOutlined />,
            label: <Link to="/update">更新</Link>,
        }
    ], []);

    return (
        <Layout className="all-layout">
            <Header className="header small-header">
                {isMobile && (
                    <Button
                        type="text"
                        icon={<MenuOutlined />}
                        className="mobile-menu-button"
                        aria-label="打开导航菜单"
                        aria-expanded={drawerOpen}
                        onClick={() => setDrawerOpen(true)}
                    />
                )}
                <h3 className="logo-text">Bililive-go</h3>
            </Header>
            <Layout>
                {!isMobile && (
                    <Sider
                        className="side-bar"
                        width={200}
                        collapsedWidth={60}
                        style={{ background: '#fff' }}
                        trigger={null}
                        collapsible
                        collapsed={collapsed}
                    >
                        {/* 折叠按钮在顶部，与菜单图标对齐 */}
                        <div style={{
                            padding: '12px 0',
                            borderBottom: '1px solid #f0f0f0',
                            width: '100%'
                        }}>
                            <Button
                                type="text"
                                icon={collapsed ? <MenuUnfoldOutlined /> : <MenuFoldOutlined />}
                                aria-label={collapsed ? '展开菜单' : '收起菜单'}
                                aria-expanded={!collapsed}
                                onClick={toggleCollapsed}
                                style={{
                                    fontSize: 16,
                                    width: '100%',
                                    textAlign: 'left',
                                    paddingLeft: collapsed ? 20 : 24,
                                    height: 40
                                }}
                            >
                                {!collapsed && '收起菜单'}
                            </Button>
                        </div>
                        <Menu
                            mode="inline"
                            selectedKeys={selectedKeys}
                            inlineCollapsed={collapsed}
                            style={{ borderRight: 0 }}
                            items={menuItems}
                        />
                    </Sider>
                )}
                {isMobile && (
                    <Drawer
                        title="导航菜单"
                        placement="left"
                        open={drawerOpen}
                        onClose={() => setDrawerOpen(false)}
                        size={240}
                        className="mobile-nav-drawer"
                        styles={{ body: { padding: 0 } }}
                    >
                        <Menu
                            mode="inline"
                            selectedKeys={selectedKeys}
                            style={{ borderRight: 0 }}
                            items={menuItems}
                            onClick={() => setDrawerOpen(false)}
                        />
                    </Drawer>
                )}
                <Layout className="content-padding">
                    <Content
                        className="inside-content-padding"
                        style={{
                            background: '#fff',
                            margin: 0,
                            minHeight: 280,
                            overflow: 'auto',
                        }}>
                        {children}
                    </Content>
                </Layout>
            </Layout>
        </Layout>
    );
};

const RootLayout: React.FC<Props> = ({ children }) => {
    return (
        <Router>
            <LayoutShell>{children}</LayoutShell>
        </Router>
    );
};

export default RootLayout;
