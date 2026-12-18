import { renderHook, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { useOrphanedPods } from './useOrphanedPods';
import { fetchAppOrphanedPods, fetchOrphanedPods } from '../utils/api';

vi.mock('../utils/api', () => ({ fetchOrphanedPods: vi.fn(), fetchAppOrphanedPods: vi.fn() }));

beforeEach(() => {
  vi.mocked(fetchOrphanedPods).mockReset();
  vi.mocked(fetchAppOrphanedPods).mockReset();
});

describe('useOrphanedPods', () => {
  it('asks for the namespace in the cluster it belongs to', async () => {
    vi.mocked(fetchOrphanedPods).mockResolvedValue({ orphanedPods: [], totalWastedCost: 0 });

    const { result } = renderHook(() => useOrphanedPods('shop', undefined, undefined, 'eks-prod'));

    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(fetchOrphanedPods).toHaveBeenCalledWith('shop', 'eks-prod');
  });

  it('asks again when only the cluster changes', async () => {
    vi.mocked(fetchOrphanedPods).mockResolvedValue({ orphanedPods: [], totalWastedCost: 0 });

    const { result, rerender } = renderHook(({ cluster }) => useOrphanedPods('shop', undefined, undefined, cluster), {
      initialProps: { cluster: 'eks-a' },
    });
    await waitFor(() => expect(result.current.loading).toBe(false));
    rerender({ cluster: 'eks-b' });
    await waitFor(() => expect(fetchOrphanedPods).toHaveBeenCalledWith('shop', 'eks-b'));

    expect(fetchOrphanedPods).toHaveBeenCalledTimes(2);
  });
});
