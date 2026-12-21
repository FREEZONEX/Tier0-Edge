import type {createAppDataClient, RecordRow} from '../src/index.ts';

type WorkOrder = {title: string; priority: number; done: boolean};

export function workOrdersService(
  data: ReturnType<typeof createAppDataClient>,
  authorize: (action: 'read' | 'create' | 'complete') => Promise<void>,
) {
  return {
    async create(input: Omit<WorkOrder, 'done'>, options: {id?: string; idempotencyKey?: string} = {}) {
      await authorize('create');
      const orders = await data.collection<WorkOrder>('orders');
      return orders.insertOne({...input, done: false}, options);
    },
    async list(limit?: number, done?: boolean) {
      await authorize('read');
      const orders = await data.collection<WorkOrder>('orders');
      return orders.find({limit, filter: done === undefined ? {} : {done}});
    },
    async complete(order: RecordRow<WorkOrder>, options: {idempotencyKey?: string} = {}) {
      await authorize('complete');
      const orders = await data.collection<WorkOrder>('orders');
      return orders.updateOne({_id: order.id}, {$set: {done: true}}, {...options, expectedRevision: order.revision});
    },
  };
}
