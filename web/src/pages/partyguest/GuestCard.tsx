import type { ReactNode } from "react";
import { AuthBackground } from "@/components/auth/AuthBackground";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";

/** The guest page's card: the signed-out screens' look, without anything that reads the account. */
export function GuestCard({
  title,
  description,
  children,
}: {
  title: string;
  description?: string;
  children?: ReactNode;
}) {
  return (
    <main className="auth-shell">
      <AuthBackground />
      <Card className="auth-card glass panel-border w-full max-w-sm min-w-0 border-0 wrap-anywhere">
        <CardHeader>
          <CardTitle className="text-3xl font-extrabold tracking-[-0.04em]" dir="auto">
            <h1>{title}</h1>
          </CardTitle>
          {description ? (
            <CardDescription className="mt-2 text-sm leading-6" dir="auto">
              {description}
            </CardDescription>
          ) : null}
        </CardHeader>
        {children ? <CardContent>{children}</CardContent> : null}
      </Card>
    </main>
  );
}
