import { useMutation } from "@tanstack/react-query";
import { createAdminSignInLink } from "@/api/v2/adminUsers";

/** Makes a single-use sign-in link for an account, for a person who lost
 * every device. */
export function useCreateSignInLink() {
  return useMutation({
    retry: false,
    mutationFn: ({ id, sendEmail }: { id: number; sendEmail: boolean }) =>
      createAdminSignInLink(id, sendEmail),
    gcTime: 0,
  });
}
