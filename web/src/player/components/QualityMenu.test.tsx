import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { makeFileVersion } from "@/pages/ItemDetail/itemDetail.test-support";
import { QualityMenu } from "./QualityMenu";

it("distinguishes cuts and parts at identical quality and switches to the selected file", () => {
  const onSwitch = vi.fn();
  const files = [
    { file_id: 7 },
    {
      file_id: 8,
      edition_key: "extended_cut",
      presentation_part_index: 1,
      presentation_part_total: 2,
    },
    {
      file_id: 9,
      edition_key: "extended_cut",
      presentation_part_index: 2,
      presentation_part_total: 2,
    },
    { file_id: 10, edition_key: "directors_cut", edition_raw: "Director’s Cut" },
  ];
  render(
    <QualityMenu
      options={[]}
      activeId="auto"
      isTranscoding={false}
      error={null}
      onSelect={vi.fn()}
      versions={files.map((file) => ({
        file: makeFileVersion({ ...file, codec_video: "hevc" }),
        isCurrentSource: file.file_id === 7,
        isRequestedSource: file.file_id === 7,
      }))}
      onSwitchVersion={onSwitch}
    />,
  );
  fireEvent.click(screen.getByRole("button"));
  expect(screen.getByRole("menuitem", { current: true })).toHaveTextContent("Standard");
  expect(screen.getByRole("menuitem", { name: /Director’s Cut/ })).toBeVisible();
  fireEvent.click(screen.getByRole("menuitem", { name: /Extended Cut.*1080p HEVC.*Part 2/ }));
  expect(onSwitch).toHaveBeenCalledWith(9);
});
