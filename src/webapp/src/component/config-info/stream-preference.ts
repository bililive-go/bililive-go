import type { StreamPreference } from './shared-fields';

interface StreamPreferenceFields {
  quality?: string;
  attributes?: { key: string; value: string }[];
}

export function streamPreferenceFormValues(preference?: StreamPreference | null) {
  // setFieldsValue 会合并旧值，恢复继承时也要显式重置清晰度和属性列表。
  return {
    quality: preference?.quality ?? '',
    attributes: Object.entries(preference?.attributes ?? {}).map(([key, value]) => ({ key, value })),
  };
}

// onValuesChange 只在用户编辑时触发。保留顶层标记供自动刷新使用，保存时区分两个子字段。
export function trackConfigChanges(dirty: Set<string>, changes: Record<string, unknown>) {
  Object.keys(changes).forEach(key => dirty.add(key));
  Object.keys(changes.stream_preference ?? {}).forEach(key => dirty.add(`stream_preference.${key}`));
}

export function streamPreferenceUpdates(fields: StreamPreferenceFields | undefined, dirty: Set<string>) {
  if (!fields || !dirty.has('stream_preference')) return undefined;

  // PATCH 省略字段会保留旧值，只有主动清空才发送空字符串或空对象。
  const updates: StreamPreference = {};
  if (dirty.has('stream_preference.quality')) {
    updates.quality = fields.quality ?? '';
  }
  if (dirty.has('stream_preference.attributes')) {
    updates.attributes = Object.fromEntries((fields.attributes ?? [])
      .filter(({ key, value }) => key && value !== undefined)
      .map(({ key, value }) => [key, value]));
  }
  return updates;
}
