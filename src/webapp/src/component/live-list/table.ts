export const statusTags = ['初始化', '监控中', '录制中', '录制准备中', '仅提醒', '已停止'];
const mainStatuses = ['已停止', '监控中', '录制准备中', '录制中'];

// 首个标签是主状态。附加标签只在同一组内排序，避免仅提醒的录制被排到监控中之后。
export function compareRunStatus(a: string[], b: string[]): number {
    return mainStatuses.indexOf(a[0]) - mainStatuses.indexOf(b[0])
        || Number(b.includes('初始化')) - Number(a.includes('初始化'))
        || Number(b.includes('仅提醒')) - Number(a.includes('仅提醒'));
}

export interface SortInfo {
    columnKey: string | null;
    order: 'ascend' | 'descend' | null;
}

export interface FilterInfo {
    tags: string[] | null;
    address: string[] | null;
}

function readPreference(key: string) {
    try {
        return JSON.parse(localStorage.getItem(key) ?? 'null');
    } catch (error) {
        console.error('加载直播间列表偏好失败', error);
        return null;
    }
}

export function loadSortInfo(): SortInfo {
    const saved = readPreference('liveListSortedInfo');
    // 旧版已用两个 null 表示用户主动取消排序，与首次访问区分开。
    if (saved?.columnKey === null && saved.order === null) return saved;
    if (['name', 'address', 'tags'].includes(saved?.columnKey)
        && (saved.order === 'ascend' || saved.order === 'descend')) return saved;
    return { columnKey: 'tags', order: 'descend' };
}

export function loadFilterInfo(): FilterInfo {
    const saved = readPreference('liveListFilteredInfo');
    return {
        tags: Array.isArray(saved?.tags) ? statusTags.filter(tag => saved.tags.includes(tag)) : null,
        address: Array.isArray(saved?.address) ? saved.address.filter((v: unknown) => typeof v === 'string') : null,
    };
}

export function savePreference(key: 'liveListSortedInfo' | 'liveListFilteredInfo', value: SortInfo | FilterInfo) {
    try {
        localStorage.setItem(key, JSON.stringify(value));
    } catch (error) {
        console.error('保存直播间列表偏好失败', error);
    }
}
