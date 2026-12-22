import { fireEvent, render } from "@testing-library/react";
import { RadioGroup as RadioGroupPrimitive } from "radix-ui";
import { describe, expect, it } from "vitest";

import type { CollectionTemplate } from "@/lib/collectionTemplates";
import { CollectionTemplateCard } from "./CollectionTemplateCard";

const baseTemplate: CollectionTemplate = {
  id: "mdblist_misc_studio_ghibli",
  title: "Studio Ghibli",
  description: "Curated Studio Ghibli films",
  icon: "🎬",
  category: "editorial",
  source: "mdblist",
  media_kind: "movie",
  poster_path: "/images/collection-templates/mdblist_misc_studio_ghibli.jpg",
};

describe("CollectionTemplateCard", () => {
  it("loads the WebP thumbnail for bundled template posters and falls back to the JPG on error", () => {
    const { container } = render(
      <RadioGroupPrimitive.Root>
        <CollectionTemplateCard template={baseTemplate} />
      </RadioGroupPrimitive.Root>,
    );

    const img = container.querySelector("img");
    expect(img).not.toBeNull();
    expect(img).toHaveAttribute(
      "src",
      "/images/collection-templates/thumbs/mdblist_misc_studio_ghibli.webp",
    );
    expect(img).toHaveAttribute("loading", "lazy");
    expect(img).toHaveAttribute("decoding", "async");

    fireEvent.error(img!);
    expect(img).toHaveAttribute("src", baseTemplate.poster_path);
  });

  it("leaves non-bundled poster URLs unchanged", () => {
    const externalUrl = "https://images.example/templates/trending-movies.jpg";
    const { container } = render(
      <RadioGroupPrimitive.Root>
        <CollectionTemplateCard template={{ ...baseTemplate, poster_path: externalUrl }} />
      </RadioGroupPrimitive.Root>,
    );

    const img = container.querySelector("img");
    expect(img).toHaveAttribute("src", externalUrl);
  });
});
