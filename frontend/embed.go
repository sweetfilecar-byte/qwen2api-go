package main

import (
	_ "embed"
)

// Frontend holds the built React app static files.
// When the frontend/dist directory exists and is populated,
// replace the line below and uncomment the embed directive.
//
//go:embed frontend/dist/*
var Frontend embed.FS

// Placeholder: since the React app hasn't been built yet (npm install requires
// admin approval in this environment), we embed an empty FS.
// In production, after running `npm run build` in the frontend directory:
//   1. Uncomment the go:embed directive above
//   2. Replace `Frontend embed.FS` with `Frontend embed.FS`
//   3. The handler in api/server.go will automatically serve it
