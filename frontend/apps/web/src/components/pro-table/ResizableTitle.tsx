import type { FC, HTMLAttributes } from 'react';
import ColumnResizeHandle from './ColumnResizeHandle';
import type { TitlePropsType } from './types.ts';

export const ResizableTitle: FC<Readonly<HTMLAttributes<HTMLTableCellElement> & TitlePropsType>> = (props) => {
  const { changeWidth, minWidth = 100, maxWidth, children, ...restProps } = props;
  return (
    <th {...restProps} title={Array.isArray(children) && children.length > 1 ? children[1] : undefined}>
      {children}
      {changeWidth && <ColumnResizeHandle minWidth={minWidth} maxWidth={maxWidth} onResize={changeWidth} />}
    </th>
  );
};
