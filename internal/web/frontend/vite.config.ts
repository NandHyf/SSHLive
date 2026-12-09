import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// base './':产物被 go:embed 后由任意路径前缀(含 /webui/)挂载,必须相对引用
export default defineConfig({
  base: './',
  plugins: [react()],
  build: { outDir: 'dist' },
})
