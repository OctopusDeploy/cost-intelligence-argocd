import { useEffect, useState } from 'react';
import api, { ClusterChoice } from '../utils/api';

export interface UseClustersResult {
  clusters: ClusterChoice[];
  // loaded is true once the service answered with a list that is final. A failure, or an answer given
  // before the service read the cluster names, leaves it false, so what the list lacks is not taken for
  // a cluster that does not exist.
  loaded: boolean;
}

// useClusters lists the clusters the cluster-wide pages can show, this one first. It is empty when the
// cost backend measures only this cluster, and until the answer is in.
export function useClusters(): UseClustersResult {
  const [result, setResult] = useState<UseClustersResult>({ clusters: [], loaded: false });
  useEffect(() => {
    let current = true;
    void api.loadClusters().then(list => {
      if (current) setResult({ clusters: list?.clusters ?? [], loaded: list?.complete === true });
    });
    return () => {
      current = false;
    };
  }, []);
  return result;
}
