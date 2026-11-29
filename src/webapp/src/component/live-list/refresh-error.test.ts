import { formatForceRefreshError } from './refresh-error';

describe('formatForceRefreshError', () => {
    it('展示后端返回的依赖工具未就绪提示', () => {
        const err = new Error('平台依赖的工具尚未就绪: bililive-tools 尚未就绪（正在下载或启动中）');
        expect(formatForceRefreshError(err)).toBe(
            '强制刷新失败：平台依赖的工具尚未就绪: bililive-tools 尚未就绪（正在下载或启动中）'
        );
    });

    it('剥离旧版或通用 500 响应的英文 force refresh failed 前缀', () => {
        const err = new Error('force refresh failed: 平台依赖的工具尚未就绪: bililive-tools 尚未就绪（正在下载或启动中）');
        expect(formatForceRefreshError(err)).toBe(
            '强制刷新失败：平台依赖的工具尚未就绪: bililive-tools 尚未就绪（正在下载或启动中）'
        );
    });

    it('支持从普通字符串或对象 err_msg / message 提取原因', () => {
        expect(formatForceRefreshError('网络超时')).toBe('强制刷新失败：网络超时');
        expect(formatForceRefreshError({ err_msg: '房间不存在' })).toBe('强制刷新失败：房间不存在');
        expect(formatForceRefreshError({ message: '请求被限流' })).toBe('强制刷新失败：请求被限流');
    });

    it('避免重复拼接强制刷新失败前缀', () => {
        expect(formatForceRefreshError('强制刷新失败：上游返回 403')).toBe('强制刷新失败：上游返回 403');
    });

    it('无可用错误详情时回退到默认文案', () => {
        expect(formatForceRefreshError(null)).toBe('强制刷新失败');
        expect(formatForceRefreshError(undefined)).toBe('强制刷新失败');
        expect(formatForceRefreshError(new Error('   '))).toBe('强制刷新失败');
        expect(formatForceRefreshError(new Error('force refresh failed:   '))).toBe('强制刷新失败');
    });
});
