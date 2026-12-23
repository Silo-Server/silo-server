import type { ReactNode } from "react";
import { Link } from "react-router";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { AuthBackground } from "@/components/auth/AuthBackground";
import { AuthLanguagePicker } from "@/components/auth/AuthLanguagePicker";
import { useT } from "@/i18n";
import { hasArabicScript } from "@/lib/direction";

/** The signed-out account screens' card (password reset and its request). */
export function AuthCard({
  eyebrow,
  title,
  description,
  children,
}: {
  eyebrow?: string;
  title: string;
  description?: string;
  children: ReactNode;
}) {
  return (
    <div className="auth-shell">
      <AuthBackground />
      <AuthLanguagePicker />
      <Card className="auth-card glass panel-border w-full max-w-sm min-w-0 border-0 wrap-anywhere">
        <CardHeader>
          {eyebrow && (
            <p
              className="text-muted-foreground font-mono text-[0.6875rem] font-semibold tracking-[0.1em] uppercase"
              data-cursive={hasArabicScript(eyebrow) || undefined}
            >
              {eyebrow}
            </p>
          )}
          <CardTitle className="text-3xl font-extrabold tracking-[-0.04em]">{title}</CardTitle>
          {description && (
            <CardDescription className="mt-2 text-sm leading-6">{description}</CardDescription>
          )}
        </CardHeader>
        <CardContent>{children}</CardContent>
      </Card>
    </div>
  );
}

export function SignInHint() {
  const t = useT();
  return (
    <p className="text-muted-foreground mt-4 text-center text-sm">
      {t("web.auth.card.rememberedIt", {
        link: (chunks) => (
          <Link to="/login" className="text-foreground underline hover:no-underline">
            {chunks}
          </Link>
        ),
      })}
    </p>
  );
}
