import { Suspense, useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Outlet } from "react-router";
import { ErrorBoundary } from "@/components/ErrorBoundary";
import { RouteLoading } from "@/components/RouteLoading";
import { Toaster } from "@/components/ui/sonner";
import { LocaleProvider } from "@/hooks/useAppLocale";
import { DateTimeFormatProvider } from "@/hooks/useDateTimeFormat";
import { ThemeProvider } from "@/hooks/useTheme";

/**
 * The root of the Watch Party guest page, used in place of the app's own. It
 * leaves out every provider that reads the account, so that a browser with
 * someone signed in sends nothing of theirs from here.
 */
export function PartyGuestShell() {
  const [queryClient] = useState(() => new QueryClient());
  return (
    <QueryClientProvider client={queryClient}>
      <ErrorBoundary>
        <ThemeProvider>
          <LocaleProvider>
            <DateTimeFormatProvider>
              <Suspense fallback={<RouteLoading />}>
                <Outlet />
              </Suspense>
              <Toaster />
            </DateTimeFormatProvider>
          </LocaleProvider>
        </ThemeProvider>
      </ErrorBoundary>
    </QueryClientProvider>
  );
}
