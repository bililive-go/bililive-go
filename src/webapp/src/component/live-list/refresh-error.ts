// 格式化强制刷新失败时的前端提示文案，优先展示后端返回的具体原因（例如依赖工具正在下载或启动中）。
export function formatForceRefreshError(error: unknown): string {
    let detail = '';

    if (error instanceof Error) {
        detail = error.message;
    } else if (typeof error === 'string') {
        detail = error;
    } else if (error && typeof error === 'object') {
        const record = error as { err_msg?: unknown; message?: unknown };
        if (typeof record.err_msg === 'string') {
            detail = record.err_msg;
        } else if (typeof record.message === 'string') {
            detail = record.message;
        }
    }

    detail = detail.trim().replace(/^force refresh failed:\s*/i, '').trim();
    if (!detail) {
        return '强制刷新失败';
    }
    if (detail.startsWith('强制刷新失败')) {
        return detail;
    }
    return `强制刷新失败：${detail}`;
}
