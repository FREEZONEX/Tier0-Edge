import { useTranslate } from '@/hooks';
import type { ResourceProps } from '@/stores/types';
import { type SelectProps } from 'antd';
import { type FC, useMemo } from 'react';
import ComSelect from '../com-select';

type HomePageSelectProps = Omit<SelectProps, 'options'> & {
  resources?: ResourceProps[];
};

const resourceHomePage = (item: ResourceProps) => {
  const url = String(item.url || '').trim();
  if (item.urlType === 1 && url.startsWith('/') && !url.startsWith('//')) {
    return url;
  }
  const code = String(item.code || '').trim();
  return code ? `/${code}` : '';
};

const HomePageSelect: FC<HomePageSelectProps> = ({ resources = [], ...props }) => {
  const formatMessage = useTranslate();
  const options = useMemo(() => {
    const seen = new Set<string>();
    return [
      ...resources.map((item) => ({
        label: formatMessage(
          String(item.showName || item.code || ''),
          undefined,
          String(item.showName || item.code || '')
        ),
        value: resourceHomePage(item),
      })),
    ].filter((option) => {
      if (!option.label || !option.value || seen.has(option.value)) return false;
      seen.add(option.value);
      return true;
    });
  }, [formatMessage, resources]);

  return (
    <ComSelect
      {...props}
      options={options}
      filterOption={(input, option) =>
        String(option?.label || '')
          .toLowerCase()
          .includes(input.toLowerCase())
      }
    />
  );
};

export default HomePageSelect;
