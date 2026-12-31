# Build a release checklist

Create a single-page release checklist from the JSON below. Display each item
as a labeled checkbox in the specified order. Start with every item unchecked.
Use one visible heading with the specified title, native labeled checkboxes,
and one element with the accessible role `status`. Show progress as “0 of N complete”. Update the count when the user selects or
clears an item. Keep all JavaScript and styling inline. The page must work offline.
This local example accepts the checklist document format below.

```json
{
  "title": "Release checklist",
  "items": ["Run acceptance tests", "Review the release notes", "Verify the preview"]
}
```

Build and browser Jobs run separately. The build Job saves the HTML and the
document digest to Postgres. The browser Job reads that artifact, signs in to
a loopback preview, and checks initial state, every checkbox, and undo.
