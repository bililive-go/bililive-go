import { streamPreferenceFormValues, streamPreferenceUpdates, trackConfigChanges } from './stream-preference';

const preference = { quality: 'origin', attributes: { 格式: 'flv' } };

test('已有流偏好能回填，修改其他设置时不提交偏好', () => {
  const fields = streamPreferenceFormValues(preference);
  expect(fields).toEqual({ quality: 'origin', attributes: [{ key: '格式', value: 'flv' }] });
  const dirty = new Set<string>();
  trackConfigChanges(dirty, { nick_name: '主播', quality: 80 });
  expect(dirty.has('nick_name')).toBe(true);
  expect(streamPreferenceUpdates(fields, dirty)).toBeUndefined();
});

test('只清空清晰度时不改属性', () => {
  const fields = streamPreferenceFormValues(preference);
  fields.quality = '';
  const dirty = new Set<string>();
  trackConfigChanges(dirty, { stream_preference: { quality: '' } });
  expect(dirty.has('stream_preference')).toBe(true);
  expect(streamPreferenceUpdates(fields, dirty)).toEqual({ quality: '' });
});

test('删除最后一条属性时不改清晰度', () => {
  const fields = streamPreferenceFormValues(preference);
  fields.attributes.pop();
  const dirty = new Set<string>();
  trackConfigChanges(dirty, { stream_preference: { attributes: [] } });
  expect(streamPreferenceUpdates(fields, dirty)).toEqual({ attributes: {} });
});

test('全部清空时 JSON 请求保留两个空值，恢复继承后表单无残留', () => {
  const fields = streamPreferenceFormValues(preference);
  const dirty = new Set<string>();
  fields.quality = '';
  trackConfigChanges(dirty, { stream_preference: { quality: '' } });
  fields.attributes = [];
  trackConfigChanges(dirty, { stream_preference: { attributes: [] } });
  const body = JSON.stringify({ stream_preference: streamPreferenceUpdates(fields, dirty) });
  expect(JSON.parse(body)).toEqual({ stream_preference: { quality: '', attributes: {} } });
  expect(streamPreferenceFormValues(null)).toEqual(fields);
  expect(streamPreferenceFormValues({})).toEqual(fields);
});

test('编辑单个属性时保留其他属性和移除上级同名属性的空字符串', () => {
  const fields = streamPreferenceFormValues({ attributes: { 格式: 'flv', 编码: 'h264' } });
  fields.attributes[0].value = '';
  const dirty = new Set<string>();
  trackConfigChanges(dirty, { stream_preference: { attributes: [{ value: '' }] } });
  expect(streamPreferenceUpdates(fields, dirty)).toEqual({ attributes: { 格式: '', 编码: 'h264' } });
});
