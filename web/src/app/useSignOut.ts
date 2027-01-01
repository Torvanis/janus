import { useNavigate } from 'react-router-dom';
import { useQueryClient } from '@tanstack/react-query';
import { api } from '../lib/api';
import { clearAppCaches } from '../lib/pwa';
import { useToast } from '../components/ui';

/**
 * Ends the session and leaves for the signed-out page. When the server could
 * not end it (its database is unavailable) the person stays signed in and is
 * told so, because the session still works.
 */
export function useSignOut(): () => Promise<void> {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();
  return async () => {
    try {
      await api.post('/auth/logout');
    } catch (error) {
      toast((error as Error).message, 'danger');
      return;
    }
    queryClient.clear();
    void clearAppCaches();
    navigate('/auth/signed-out?reason=manual', { replace: true });
  };
}
