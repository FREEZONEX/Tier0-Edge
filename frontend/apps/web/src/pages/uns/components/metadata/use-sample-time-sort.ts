import { useState } from 'react';
import type { TableColumnType, TableProps } from 'antd';
import type { UnsSample } from '@/apis/core-api/uns-metadata';

export default function useSampleTimeSort(reload: () => void) {
  const [timeOrder, setTimeOrder] = useState<1 | -1>(-1);
  const timeSorter = {
    sorter: true,
    sortOrder: timeOrder === 1 ? 'ascend' : 'descend',
    sortDirections: ['descend', 'ascend', 'descend'],
  } satisfies TableColumnType<UnsSample>;
  const onTimeSort: TableProps<UnsSample>['onChange'] = (_, __, sorter, extra) => {
    if (extra.action !== 'sort') return;
    const sort = Array.isArray(sorter) ? sorter[0] : sorter;
    setTimeOrder(sort?.order === 'ascend' ? 1 : -1);
    reload();
  };
  return { timeOrder, timeSorter, onTimeSort };
}
