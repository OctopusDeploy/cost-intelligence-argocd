import { act, renderHook } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { useClusters } from './useClusters';
import api, { ClusterList } from '../utils/api';

vi.mock('../utils/api', () => ({ default: { loadClusters: vi.fn() } }));

const answer = (list: ClusterList | null) => vi.mocked(api.loadClusters).mockResolvedValue(list);

beforeEach(() => {
  vi.mocked(api.loadClusters).mockReset();
});

describe('useClusters', () => {
  it('has no clusters and is not loaded until the service answers', () => {
    vi.mocked(api.loadClusters).mockReturnValue(new Promise(() => {}));

    const { result } = renderHook(() => useClusters());

    expect(result.current).toEqual({ clusters: [], loaded: false });
  });

  it('is loaded once the service answers with a final list', async () => {
    answer({ clusters: [{ id: 'eks-hub', local: true }, { id: 'eks-eu' }], complete: true });

    const { result } = renderHook(() => useClusters());
    await act(async () => {});

    expect(result.current).toEqual({ clusters: [{ id: 'eks-hub', local: true }, { id: 'eks-eu' }], loaded: true });
  });

  it('is not loaded when the request failed', async () => {
    answer(null);

    const { result } = renderHook(() => useClusters());
    await act(async () => {});

    expect(result.current).toEqual({ clusters: [], loaded: false });
  });

  it('is not loaded when the service had not read the cluster names yet, though it lists the clusters it has', async () => {
    answer({ clusters: [{ id: 'eks-hub', local: true }], complete: false });

    const { result } = renderHook(() => useClusters());
    await act(async () => {});

    expect(result.current).toEqual({ clusters: [{ id: 'eks-hub', local: true }], loaded: false });
  });
});
