import React from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import DanmakuPanel, { DanmakuMessage } from './index';

jest.mock('antd', () => ({ Tooltip: ({ children }: React.PropsWithChildren) => children }));
jest.mock('@ant-design/icons', () => ({ VerticalAlignBottomOutlined: () => null }));

test('实时弹幕区分黑色和未指定的颜色', () => {
  const message: DanmakuMessage = { type: 'danmaku', username: '', content: '测试', timestamp: 1 };
  const panel = document.createElement('div');
  panel.innerHTML = renderToStaticMarkup(
    <DanmakuPanel messages={[{ ...message, color: 0 }, message, { ...message, color: 0x123456 }]} />
  );
  const contents = panel.querySelectorAll<HTMLElement>('.dm-content');
  expect(contents[0].style.color).toBe('rgb(0, 0, 0)');
  expect(contents[0].classList.contains('dm-content-black')).toBe(true);
  expect(contents[1].style.color).toBe('');
  expect(contents[2].style.color).toBe('rgb(18, 52, 86)');
});
