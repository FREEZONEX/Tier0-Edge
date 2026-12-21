import { isArray } from 'lodash-es';
import { type Key, useCallback, useEffect, useRef, useState } from 'react';
interface UsePaginationParams {
  enabled?: boolean;
  initPageSize?: number; // 每页大小，默认为10
  initPageSizes?: number[];
  initPage?: number; // 初始页码，默认为1
  fetchApi: any; // API 函数，返回数据及总数
  // 默认参数
  defaultParams?: any;
  // 首次是否请求
  firstNotGetData?: boolean;
  onSuccessCallback?: (data: any) => void;
  autoRefresh?: boolean; // 是否自动刷新
  refreshInterval?: number; // 自动刷新间隔，单位毫秒
  rowKey?: string;
  /** 默认排序 */
  defaultSort?:
    | {
        orderCode?: string;
        isAsc?: boolean;
      }
    | { [key: string]: any };
  /** 是否累加数据，默认为false，即覆盖数据 */
  appendData?: boolean;
}

const usePagination = <T>({
  enabled = true,
  initPageSize = 20,
  initPage = 1,
  initPageSizes: _initPageSizes = [10, 20, 30, 50, 100],
  fetchApi,
  defaultParams = {},
  firstNotGetData,
  onSuccessCallback,
  autoRefresh = false,
  refreshInterval = 5000, // 默认5秒
  rowKey = 'id',
  defaultSort = {},
  appendData = false,
}: UsePaginationParams) => {
  const initPageSizes = _initPageSizes.includes(initPageSize)
    ? _initPageSizes
    : [..._initPageSizes, initPageSize].sort((a, b) => a - b);
  const [selectedRowKeys, setSelectedRowKeys] = useState<Key[]>([]);
  const [selectedRows, setSelectedRows] = useState<any[]>([]);
  const firstUpdate = useRef(firstNotGetData === true);
  const [data, setData] = useState<T[]>([]);
  const [loading, setLoading] = useState(false);
  const totalRef = useRef(0);
  const refreshTimerRef = useRef<NodeJS.Timeout | null>(null);
  const abortControllerRef = useRef<AbortController | null>(null);
  const [paramsData, setParamsData] = useState({
    pageSize: initPageSize,
    pageNo: initPage,
    searchFormData: {},
    sortData: defaultSort,
  });

  const cancelRequest = useCallback(() => {
    if (abortControllerRef.current) {
      abortControllerRef.current.abort();
      abortControllerRef.current = null;
    }
  }, []);

  const clearTime = useCallback(() => {
    if (refreshTimerRef.current) {
      clearTimeout(refreshTimerRef.current);
      refreshTimerRef.current = null;
    }
  }, []);

  const getData = (needLoading = true, { clearSelect }: { clearSelect?: boolean } = {}) => {
    if (!enabled) return;
    clearTime();
    cancelRequest(); // 取消之前的请求
    const controller = new AbortController();
    abortControllerRef.current = controller;
    if (needLoading) {
      setLoading(true);
    }
    fetchApi(
      {
        ...defaultParams,
        ...paramsData.searchFormData,
        ...paramsData.sortData,
        pageSize: paramsData.pageSize,
        pageNo: paramsData.pageNo,
      },
      {
        signal: controller.signal,
      }
    )
      .then((data: any) => {
        if (controller.signal.aborted) {
          return; // 如果请求被中止，则不处理响应
        }
        // 根据appendData参数决定是追加数据还是覆盖数据
        if (appendData && paramsData.pageNo > 1) {
          setData((prevData) => [...prevData, ...(data?.data || [])]);
        } else {
          setData(data?.data);
        }
        totalRef.current = data?.total ?? 0;
        if (onSuccessCallback) {
          onSuccessCallback?.(data);
        }
        const page = data?.pageNo ?? 1;
        if (paramsData.pageNo !== page) {
          setParamsData((o) => ({ ...o, pageNo: page }));
        }
        if (data?.data?.length === 0 && data?.pageNo > 1) {
          setParamsData((o) => ({ ...o, pageNo: data?.pageNo - 1 }));
        }
      })
      .catch((error: any) => {
        if (error.name === 'AbortError') {
          console.log('Fetch aborted');
        } else {
          // 处理其他错误
          console.error('Fetch error:', error);
        }
      })
      .finally(() => {
        if (controller.signal.aborted) {
          if (needLoading && !abortControllerRef.current) setLoading(false);
          return;
        }
        if (clearSelect) {
          setSelectedRows([]);
          setSelectedRowKeys([]);
        }
        if (needLoading) {
          setLoading(false);
        }
        if (autoRefresh) {
          refreshTimerRef.current = setTimeout(() => getData(false), refreshInterval);
        }
      });
  };

  useEffect(() => {
    if (!enabled) return;
    if (firstUpdate.current) {
      firstUpdate.current = false;
      if (autoRefresh && !firstNotGetData) {
        // 如果首次不请求数据，但开启了自动刷新，则在首次渲染后启动定时器
        refreshTimerRef.current = setTimeout(() => getData(false), refreshInterval);
      }
      return;
    }
    getData();

    return () => {
      clearTime();
      cancelRequest(); // 组件卸载时取消请求
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [enabled, paramsData, autoRefresh, refreshInterval]);

  const onPageChange = useCallback((page: number | { page: number; pageSize: number }) => {
    clearTime();
    cancelRequest();
    if (typeof page === 'number') {
      setParamsData((o) => ({
        ...o,
        pageNo: page !== 0 ? page : page + 1,
      }));
    } else {
      setParamsData((o) => ({
        ...o,
        pageNo: page.page,
        pageSize: page.pageSize,
      }));
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const reload = useCallback(() => {
    clearTime();
    cancelRequest();
    setParamsData((o) => ({
      ...o,
      pageNo: 1, // 重置页数为 1
    }));
  }, []);

  // 参数请求
  const setSearchParams = useCallback((value: any, reset: boolean = true) => {
    clearTime();
    cancelRequest();
    setParamsData((o) => {
      const searchParams = reset ? value : Object.assign(o.searchFormData || {}, value || {});
      return {
        ...o,
        pageNo: 1, // 重置页数为 1
        searchFormData: searchParams || {},
      };
    });
  }, []);

  const onShowPageSizeChange = useCallback((pageNo: number, pageSize: number) => {
    clearTime();
    cancelRequest();
    setParamsData((o) => ({
      ...o,
      pageNo,
      pageSize,
    }));
  }, []);

  const setPagination = (pageNo: number, pageSize?: number) => {
    clearTime();
    cancelRequest();
    setParamsData((o) => ({
      ...o,
      pageNo,
      pageSize: pageSize || o.pageSize,
    }));
  };

  const clearData = () => {
    clearTime();
    cancelRequest();
    setData([]);
    totalRef.current = 0;
  };
  const rowSelectionChange = (a: Key[], b?: any[]) => {
    setSelectedRowKeys(a);
    if (b) {
      setSelectedRows(b);
    } else {
      setSelectedRows(a?.map((aa) => data?.find((f: any) => f[rowKey] === aa))?.filter((f) => f));
    }
  };
  const onChange = useCallback((_a: any, _b: any, sort: any, extra: any) => {
    if (extra?.action !== 'sort') return;

    const resetSort = () =>
      setParamsData((o) => ({
        ...o,
        sortData: defaultSort,
      }));

    const resolveOrderCode = (item: any) => {
      const field = item?.field ?? item?.columnKey ?? item?.column?.dataIndex;
      if (!field) return '';
      return item?.column?.sortKey || (isArray(field) ? field.join('.') : field);
    };

    if (Array.isArray(sort)) {
      const active = sort.filter((item) => item?.order);
      if (!active.length) {
        resetSort();
        return;
      }
      if (active.length === 1) {
        const current = active[0];
        const orderCode = resolveOrderCode(current);
        if (!orderCode) {
          resetSort();
          return;
        }
        setParamsData((o) => ({
          ...o,
          sortData: {
            orderCode,
            isAsc: current.order === 'ascend',
          },
        }));
        return;
      }
      const sortData = active.map((item) => ({
        orderCode: resolveOrderCode(item),
        isAsc: item.order === 'ascend',
      }));
      setParamsData((o) => ({
        ...o,
        sortData: { sortData },
      }));
      return;
    }

    if (!sort?.order) {
      resetSort();
      return;
    }

    const orderCode = resolveOrderCode(sort);
    if (!orderCode) {
      resetSort();
      return;
    }

    setParamsData((o) => ({
      ...o,
      sortData: {
        orderCode,
        isAsc: sort.order === 'ascend',
      },
    }));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return {
    setLoading,
    loading,
    data,
    reload,
    setData,
    refreshRequest: getData,

    pagination: {
      // 总共多少个操作数字

      totalItems: totalRef.current,
      // 当前页
      page: paramsData.pageNo,
      pageSize: paramsData.pageSize,
      pageSizes: initPageSizes,
      onChange: onPageChange,
      onShowSizeChange: onShowPageSizeChange,

      total: totalRef.current,
    },
    setSearchParams,
    setPagination,
    clearData,
    hasMore: !data?.length || (data?.length || 0) < totalRef.current,
    rowSelection: {
      selectedRowKeys,
      onChange: rowSelectionChange,
    },
    selectedRows,
    // 	排序、筛选变化时触发
    onChange,
  };
};

export default usePagination;
